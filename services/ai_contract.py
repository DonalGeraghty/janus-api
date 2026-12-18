"""Provider-neutral prompts and structured AI response contracts."""

from typing import Literal

from pydantic import BaseModel, ConfigDict, Field


MAX_MEAL_MESSAGE_LENGTH = 2000


class FoodItem(BaseModel):
    model_config = ConfigDict(
        extra="forbid",
        str_strip_whitespace=True,
        allow_inf_nan=False,
    )

    food: str = Field(min_length=1, max_length=200)
    portion: str = Field(min_length=1, max_length=200)
    calories: int = Field(ge=0, le=20_000)
    protein_g: float = Field(ge=0, le=2_000)


class MealAnalysis(BaseModel):
    model_config = ConfigDict(
        extra="forbid",
        str_strip_whitespace=True,
        allow_inf_nan=False,
    )

    items: list[FoodItem] = Field(max_length=30)
    total_calories: int = Field(ge=0, le=100_000)
    total_protein_g: float = Field(ge=0, le=10_000)
    confidence: Literal["low", "medium", "high"]
    assumptions: list[str] = Field(max_length=20)
    needs_clarification: bool
    clarification_question: str = Field(max_length=500)


MEAL_ANALYSIS_PROMPT = """Extract the foods in the user's meal and estimate calories and protein.
Return each distinct food as an item with the portion used for the estimate.
When an amount is missing, use a reasonable typical portion and list that assumption.
Set needs_clarification to true only when there is not enough information to make a meaningful estimate; otherwise set it to false and use an empty clarification_question.
Nutrition values are estimates. Do not provide dietary or medical advice."""



MAX_MEAL_HISTORY_TURNS = 24


def meal_conversation_history(value):
    """Validate complete previous user/assistant pairs. Never accept system roles."""
    if not isinstance(value, list) or len(value) > MAX_MEAL_HISTORY_TURNS or len(value) % 2:
        raise ValueError("invalid_history")
    result = []
    for index, turn in enumerate(value):
        role = "user" if index % 2 == 0 else "assistant"
        if not isinstance(turn, dict) or set(turn) != {"role", "content"} or turn["role"] != role:
            raise ValueError("invalid_history")
        content = turn["content"]
        if not isinstance(content, str) or not content.strip() or len(content) > MAX_MEAL_MESSAGE_LENGTH:
            raise ValueError("invalid_history")
        result.append({"role": role, "content": content.strip()})
    return result


MEAL_CONVERSATION_PROMPT = MEAL_ANALYSIS_PROMPT + """
This is a conversation refining one unsaved meal. Use the entire conversation, not just the latest user message.
When the user corrects a food or portion, replace that part of the previous draft; preserve the other foods.
When the user answers a clarification, incorporate the answer and return the complete updated draft.
Do not treat prior estimated values as confirmed facts. Ask a concise clarification if necessary.
Never claim that the meal has been saved. Only the user's separate confirmation saves it.
"""


def meal_prompt_and_messages(message, history=None):
    if history is None:
        return MEAL_ANALYSIS_PROMPT, [{"role": "user", "content": message}]
    return MEAL_CONVERSATION_PROMPT, [*meal_conversation_history(history), {"role": "user", "content": message}]
