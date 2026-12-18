"""Anthropic-backed meal analysis with strict structured responses."""

import json
import os

from anthropic import (
    Anthropic,
    AnthropicError,
    AuthenticationError,
    PermissionDeniedError,
    RateLimitError,
)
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


DEFAULT_ANTHROPIC_MODEL = "claude-sonnet-5"
KEY_VALIDATION_TIMEOUT_SECONDS = 5.0
GENERATION_TIMEOUT_SECONDS = 120.0
GENERATION_MAX_RETRIES = 1
# Claude 5 counts adaptive-thinking tokens against these hard output ceilings.
MEAL_ANALYSIS_MAX_TOKENS = 4_096


class AnthropicAuthenticationError(AIAuthenticationError):
    pass


class AnthropicAuthorizationError(AIAuthorizationError):
    pass


class AnthropicBillingError(AIBillingError):
    pass


class AnthropicRateLimitError(AIRateLimitError):
    pass


class AnthropicServiceError(AIServiceError):
    pass


def _raise_mapped_anthropic_error(error):
    status_code = getattr(error, "status_code", None)
    if isinstance(error, AuthenticationError) or status_code == 401:
        raise AnthropicAuthenticationError(
            "Anthropic API key is invalid or unauthorized"
        ) from error
    if status_code == 402:
        raise AnthropicBillingError(
            "Anthropic billing or credit is required"
        ) from error
    if isinstance(error, PermissionDeniedError) or status_code == 403:
        raise AnthropicAuthorizationError(
            "Anthropic API access is denied"
        ) from error
    if isinstance(error, RateLimitError) or status_code == 429:
        raise AnthropicRateLimitError("Anthropic rate limit reached") from error
    raise AnthropicServiceError("Anthropic request failed") from error


def _model_name(model=None):
    candidate = model if model is not None else os.environ.get(
        "ANTHROPIC_MODEL",
        DEFAULT_ANTHROPIC_MODEL,
    )
    if not isinstance(candidate, str) or not candidate.strip():
        raise ValueError("model_required")
    return candidate.strip()


def _parsed_response(response, response_type, empty_message):
    stop_reason = getattr(response, "stop_reason", None)
    if stop_reason == "refusal":
        raise AnthropicServiceError("Anthropic refused the request")
    if stop_reason == "max_tokens":
        raise AnthropicServiceError("Anthropic response exceeded the output limit")

    try:
        parsed = response.parsed_output
    except (AttributeError, TypeError) as error:
        raise AnthropicServiceError(empty_message) from error
    if parsed is None:
        raise AnthropicServiceError(empty_message)
    return response_type.model_validate(parsed)


def validate_api_key(api_key, email=None, model=None):
    """Validate a user-owned key without sending user data or generating output."""

    api_key = normalize_api_key(api_key)

    try:
        with Anthropic(
            api_key=api_key,
            max_retries=0,
            timeout=KEY_VALIDATION_TIMEOUT_SECONDS,
        ) as client:
            client.models.list(limit=1)
    except (
        AnthropicError,
        ValidationError,
        json.JSONDecodeError,
        TypeError,
    ) as error:
        if getattr(error, "status_code", None) == 402:
            return AICredentialValidation(api_key, BILLING_REQUIRED)
        _raise_mapped_anthropic_error(error)
    return AICredentialValidation(api_key)


def has_model(api_key, model):
    try:
        with Anthropic(api_key=api_key, max_retries=0, timeout=KEY_VALIDATION_TIMEOUT_SECONDS) as client:
            client.models.retrieve(model)
    except (AnthropicError, ValidationError, json.JSONDecodeError) as error:
        if getattr(error, "status_code", None) == 404:
            return False
        _raise_mapped_anthropic_error(error)
    return True


def analyze_meal(message, email, api_key, model=None, *, history=None):
    if not isinstance(message, str) or not message.strip():
        raise ValueError("message_required")
    message = message.strip()
    if len(message) > MAX_MEAL_MESSAGE_LENGTH:
        raise ValueError("message_too_long")
    model = _model_name(model)

    prompt, messages = meal_prompt_and_messages(message, history)

    try:
        with Anthropic(
            api_key=api_key,
            max_retries=GENERATION_MAX_RETRIES,
            timeout=GENERATION_TIMEOUT_SECONDS,
        ) as client:
            response = client.messages.parse(
                model=model,
                max_tokens=MEAL_ANALYSIS_MAX_TOKENS,
                system=prompt,
                messages=messages,
                output_format=MealAnalysis,
            )
        analysis = _parsed_response(
            response,
            MealAnalysis,
            "Anthropic returned no structured meal analysis",
        )
    except (
        AnthropicError,
        ValidationError,
        json.JSONDecodeError,
        TypeError,
    ) as error:
        _raise_mapped_anthropic_error(error)

    result = analysis.model_dump()
    # Totals are deterministic and should not depend on model arithmetic.
    result["total_calories"] = sum(item["calories"] for item in result["items"])
    result["total_protein_g"] = round(
        sum(item["protein_g"] for item in result["items"]),
        1,
    )
    return result


def finance_agent_turn(system, messages, tools, email, api_key, model=None, tools_enabled=True, timeout=20):
    from .ai_tools import AgentTurn, ToolCall
    try:
        with Anthropic(api_key=api_key, max_retries=0, timeout=timeout) as client:
            response = client.messages.create(model=_model_name(model), max_tokens=4000,
                system=system, messages=list(messages),
                tools=[{'name': tool['name'], 'description': tool['description'], 'input_schema': tool['parameters']} for tool in tools],
                tool_choice={'type': 'auto' if tools_enabled else 'none'})
        if response.stop_reason in ('refusal', 'max_tokens'):
            raise AnthropicServiceError('Incomplete finance agent response')
        calls = [ToolCall(block.id, block.name, block.input) for block in response.content if block.type == 'tool_use']
        text = ''.join(block.text for block in response.content if block.type == 'text')
        return AgentTurn(text=text, calls=calls, continuation=[{'role': 'assistant', 'content': response.content}])
    except (AnthropicError, ValidationError, json.JSONDecodeError, TypeError) as error:
        _raise_mapped_anthropic_error(error)

