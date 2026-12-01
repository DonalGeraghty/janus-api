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
