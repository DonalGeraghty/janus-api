"""Mistral-backed meal analysis with strict structured responses."""

import json

import httpx
from mistralai.client import Mistral, errors
from pydantic import ValidationError

from .ai_contract import (
    MAX_MEAL_MESSAGE_LENGTH,
    MEAL_ANALYSIS_PROMPT,
    meal_prompt_and_messages,
    MealAnalysis,
)
from .ai_errors import (
    AIAuthenticationError,
    AIAuthorizationError,
    AIBillingError,
    AIRateLimitError,
    AIServiceError,
)
from .ai_validation import AICredentialValidation, BILLING_REQUIRED, normalize_api_key


KEY_VALIDATION_TIMEOUT_MS = 5_000


class MistralAuthenticationError(AIAuthenticationError):
    pass


class MistralAuthorizationError(AIAuthorizationError):
    pass


class MistralBillingError(AIBillingError):
    pass


class MistralRateLimitError(AIRateLimitError):
    pass


class MistralServiceError(AIServiceError):
    pass


def _raise_mapped_mistral_error(error):
    status_code = getattr(error, "status_code", None)
    if status_code == 401:
        raise MistralAuthenticationError(
            "Mistral API key is invalid or unauthorized"
        ) from error
    if status_code == 402:
        raise MistralBillingError(
            "Mistral billing or credit is required"
        ) from error
    if status_code == 403:
        raise MistralAuthorizationError(
            "Mistral API access is denied"
        ) from error
    if status_code == 429:
        raise MistralRateLimitError("Mistral rate limit reached") from error
    raise MistralServiceError("Mistral request failed") from error


def _normalize_model(model):
    if not isinstance(model, str) or not model.strip():
        raise ValueError("model_required")
    return model.strip()


def _parsed_response(response, response_type, empty_message):
    try:
        parsed = response.choices[0].message.parsed
    except (AttributeError, IndexError, TypeError) as error:
        raise MistralServiceError(empty_message) from error
    if parsed is None:
        raise MistralServiceError(empty_message)
    return response_type.model_validate(parsed)


def validate_api_key(api_key, email=None):
    """Validate a user-owned key without sending user data or spending tokens."""

    api_key = normalize_api_key(api_key)

    try:
        with Mistral(
            api_key=api_key,
            timeout_ms=KEY_VALIDATION_TIMEOUT_MS,
        ) as client:
            client.models.list()
    except (
        errors.MistralError,
        httpx.RequestError,
        ValidationError,
        json.JSONDecodeError,
        TypeError,
    ) as error:
        if getattr(error, "status_code", None) == 402:
            return AICredentialValidation(api_key, BILLING_REQUIRED)
        _raise_mapped_mistral_error(error)
    return AICredentialValidation(api_key)


def has_model(api_key, model):
    try:
        with Mistral(api_key=api_key, timeout_ms=KEY_VALIDATION_TIMEOUT_MS) as client:
            info = client.models.retrieve(model_id=model)
    except (errors.MistralError, httpx.RequestError, ValidationError, json.JSONDecodeError) as error:
        if getattr(error, "status_code", None) == 404:
            return False
        _raise_mapped_mistral_error(error)
    capabilities = getattr(info, "capabilities", None)
    return bool(capabilities and capabilities.completion_chat and capabilities.function_calling)


def analyze_meal(message, email, api_key, model, *, history=None):
    if not isinstance(message, str) or not message.strip():
        raise ValueError("message_required")
    message = message.strip()
    if len(message) > MAX_MEAL_MESSAGE_LENGTH:
        raise ValueError("message_too_long")
    model = _normalize_model(model)

    prompt, messages = meal_prompt_and_messages(message, history)

    try:
        with Mistral(api_key=api_key) as client:
            response = client.chat.parse(
                model=model,
                messages=[{"role": "system", "content": prompt}, *messages],
                response_format=MealAnalysis,
                temperature=0,
            )
        analysis = _parsed_response(
            response,
            MealAnalysis,
            "Mistral returned no structured meal analysis",
        )
    except (
        errors.MistralError,
        httpx.RequestError,
        ValidationError,
        json.JSONDecodeError,
        TypeError,
    ) as error:
        _raise_mapped_mistral_error(error)

    result = analysis.model_dump()
    # Totals are deterministic and should not depend on model arithmetic.
    result["total_calories"] = sum(item["calories"] for item in result["items"])
    result["total_protein_g"] = round(
        sum(item["protein_g"] for item in result["items"]), 1
    )
    return result


def finance_agent_turn(system, messages, tools, email, api_key, model, tools_enabled=True, timeout=20):
    from .ai_tools import AgentTurn, ToolCall
    try:
        with Mistral(api_key=api_key, timeout_ms=int(timeout * 1000)) as client:
            response = client.chat.complete(model=_normalize_model(model),
                messages=[{'role': 'system', 'content': system}] + list(messages),
                tools=[{'type': 'function', 'function': tool} for tool in tools],
                tool_choice='auto' if tools_enabled else 'none', max_tokens=4000,
                parallel_tool_calls=False, temperature=0, retries=None, timeout_ms=int(timeout * 1000))
        if not response.choices or response.choices[0].finish_reason == 'length':
            raise MistralServiceError('Incomplete finance agent response')
        message = response.choices[0].message
        calls = [ToolCall(call.id, call.function.name, call.function.arguments) for call in message.tool_calls or []]
        return AgentTurn(text=message.content if isinstance(message.content, str) else '', calls=calls,
                         continuation=[message.model_dump(exclude_unset=True)])
    except (errors.MistralError, httpx.RequestError, ValidationError, json.JSONDecodeError, TypeError) as error:
        _raise_mapped_mistral_error(error)

