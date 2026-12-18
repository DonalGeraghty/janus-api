"""OpenAI-backed meal analysis with a strict structured response."""

import hashlib
import hmac
import json
import os

from openai import (
    APIConnectionError,
    APIStatusError,
    APITimeoutError,
    AuthenticationError,
    OpenAI,
    PermissionDeniedError,
    RateLimitError,
)
from pydantic import ValidationError

from .ai_catalog import is_catalog_model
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
from .ai_validation import AICredentialValidation, BILLING_REQUIRED


KEY_VALIDATION_TIMEOUT_SECONDS = 5.0


class OpenAIAuthenticationError(AIAuthenticationError):
    pass


class OpenAIAuthorizationError(AIAuthorizationError):
    pass


class OpenAIBillingError(AIBillingError):
    pass


class OpenAIRateLimitError(AIRateLimitError):
    pass


class OpenAIServiceError(AIServiceError):
    pass


def _safety_identifier(email):
    secret = (
        os.environ.get("OPENAI_SAFETY_SALT")
        or os.environ.get("JWT_SECRET_KEY")
        or "dev-only-openai-safety-secret"
    )
    return hmac.new(secret.encode("utf-8"), email.encode("utf-8"), hashlib.sha256).hexdigest()


def _openai_error_code(error):
    code = getattr(error, "code", None)
    if isinstance(code, str):
        return code
    body = getattr(error, "body", None)
    if not isinstance(body, dict):
        return None
    code = body.get("code")
    if isinstance(code, str):
        return code
    nested_error = body.get("error")
    if isinstance(nested_error, dict) and isinstance(nested_error.get("code"), str):
        return nested_error["code"]
    return None


def _is_billing_error(error):
    return (
        getattr(error, "status_code", None) == 402
        or _openai_error_code(error) == "insufficient_quota"
    )


def _raise_mapped_openai_error(error):
    status_code = getattr(error, "status_code", None)
    if isinstance(error, AuthenticationError) or status_code == 401:
        raise OpenAIAuthenticationError("OpenAI API key is invalid or unauthorized") from error
    if _is_billing_error(error):
        raise OpenAIBillingError("OpenAI billing or credit is required") from error
    if isinstance(error, PermissionDeniedError) or status_code == 403:
        raise OpenAIAuthorizationError("OpenAI API access is denied") from error
    if isinstance(error, RateLimitError) or status_code == 429:
        raise OpenAIRateLimitError("OpenAI rate limit reached") from error
    raise OpenAIServiceError("OpenAI request failed") from error


def _model_name(model=None):
    return model or os.environ.get("OPENAI_MODEL", "gpt-5.6-sol")


def validate_api_key(api_key, email=None, model=None):
    if not isinstance(api_key, str):
        raise ValueError("invalid_api_key")
    api_key = api_key.strip()
    if len(api_key) < 20 or len(api_key) > 512 or any(char.isspace() for char in api_key):
        raise ValueError("invalid_api_key")

    try:
        with OpenAI(
            api_key=api_key,
            max_retries=0,
            timeout=KEY_VALIDATION_TIMEOUT_SECONDS,
        ) as client:
            client.models.list()
    except (
        AuthenticationError,
        PermissionDeniedError,
        RateLimitError,
        APIConnectionError,
        APITimeoutError,
        APIStatusError,
        ValidationError,
        json.JSONDecodeError,
        TypeError,
    ) as error:
        if _is_billing_error(error):
            return AICredentialValidation(api_key, BILLING_REQUIRED)
        _raise_mapped_openai_error(error)
    return AICredentialValidation(api_key)


def has_model(api_key, model):
    try:
        with OpenAI(api_key=api_key, max_retries=0, timeout=KEY_VALIDATION_TIMEOUT_SECONDS) as client:
            client.models.retrieve(model)
    except (APIStatusError, APIConnectionError, ValidationError, json.JSONDecodeError) as error:
        if getattr(error, "status_code", None) == 404:
            return False
        _raise_mapped_openai_error(error)
    return True


def analyze_meal(message, email, api_key, model=None, *, history=None):
    if not isinstance(message, str) or not message.strip():
        raise ValueError("message_required")
    message = message.strip()
    if len(message) > MAX_MEAL_MESSAGE_LENGTH:
        raise ValueError("message_too_long")

    model = _model_name(model)
    options = {"reasoning": {"effort": "low"}} if is_catalog_model("openai", model) else {}
    prompt, messages = meal_prompt_and_messages(message, history)

    try:
        response = OpenAI(api_key=api_key).responses.parse(
            model=model,
            input=[{"role": "system", "content": prompt}, *messages],
            text_format=MealAnalysis,
            safety_identifier=_safety_identifier(email),
            store=False,
            **options,
        )
    except (
        AuthenticationError,
        PermissionDeniedError,
        RateLimitError,
        APIConnectionError,
        APITimeoutError,
        APIStatusError,
        ValidationError,
        json.JSONDecodeError,
        TypeError,
    ) as error:
        _raise_mapped_openai_error(error)

    analysis = response.output_parsed
    if analysis is None:
        raise OpenAIServiceError("OpenAI returned no structured meal analysis")

    result = analysis.model_dump()
    # Totals are deterministic and should not depend on the model doing arithmetic correctly.
    result["total_calories"] = sum(item["calories"] for item in result["items"])
    result["total_protein_g"] = round(
        sum(item["protein_g"] for item in result["items"]), 1
    )
    return result


def finance_agent_turn(system, messages, tools, email, api_key, model=None, tools_enabled=True, timeout=20):
    """One stateless Responses API turn, preserving reasoning/tool output items."""
    from .ai_tools import AgentTurn, ToolCall
    try:
        response = OpenAI(api_key=api_key, timeout=timeout, max_retries=0).responses.create(
            model=_model_name(model), input=[{'role': 'system', 'content': system}] + list(messages),
            tools=[{'type': 'function', **tool, 'strict': False} for tool in tools],
            tool_choice='auto' if tools_enabled else 'none', max_output_tokens=4000,
            include=['reasoning.encrypted_content'], safety_identifier=_safety_identifier(email), store=False)
        if getattr(response, 'status', None) == 'incomplete':
            raise OpenAIServiceError('Incomplete finance agent response')
        output = response.output
        calls = [ToolCall(item.call_id, item.name, item.arguments) for item in output if item.type == 'function_call']
        return AgentTurn(text=response.output_text or '', calls=calls, continuation=list(output))
    except (AuthenticationError, PermissionDeniedError, RateLimitError, APIConnectionError,
            APITimeoutError, APIStatusError, ValidationError, json.JSONDecodeError, TypeError) as error:
        _raise_mapped_openai_error(error)

