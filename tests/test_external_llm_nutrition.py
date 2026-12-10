import unittest

from app import app
from services.firebase import db_state

BASE = "/api/v1/external-llm/nutrition"
MANAGE = "/api/user/external-llm-nutrition-token"


class ExternalLLMNutritionTests(unittest.TestCase):
    def setUp(self):
        db_state.users_collection_ref = None
        db_state.auth_users_memory.clear()
        db_state.nutrition_entries_memory.clear()
        self.client = app.test_client()

    def register(self, email):
        response = self.client.post("/api/auth/register", json={
            "email": email, "password": "password123",
        })
        self.assertEqual(response.status_code, 201)
        return {"Authorization": "Bearer " + response.get_json()["token"]}

    def create_token(self, headers):
        response = self.client.post(MANAGE, headers=headers)
        self.assertEqual(response.status_code, 200)
        return {"Authorization": "Bearer " + response.get_json()["token"]}

    def test_scoped_token_and_revocation(self):
        owner = self.register("owner@example.com")
        self.assertEqual(self.client.get(BASE + "/today").status_code, 401)
        self.assertEqual(self.client.get(BASE + "/today", headers=owner).status_code, 401)
        external = self.create_token(owner)
        self.assertEqual(self.client.get(BASE + "/today", headers=external).status_code, 200)
        self.assertEqual(self.client.get("/api/auth/me", headers=external).status_code, 401)
        self.assertEqual(self.client.post("/api/nutrition/entries", headers=external).status_code, 401)
        self.assertEqual(self.client.post(MANAGE, headers=external).status_code, 401)
        self.assertNotIn("token", self.client.get(MANAGE, headers=owner).get_json())
        replacement = self.create_token(owner)
        self.assertEqual(self.client.get(BASE + "/today", headers=external).status_code, 401)
        self.assertEqual(self.client.delete(MANAGE, headers=owner).status_code, 200)
        self.assertEqual(self.client.get(BASE + "/today", headers=replacement).status_code, 401)

    def test_local_day_totals_and_account_isolation(self):
        owner = self.register("owner@example.com")
        other = self.register("other@example.com")
        for headers, timestamp in [
            (owner, "2026-07-26T23:00:00Z"),
            (owner, "2026-07-27T23:00:00Z"),
            (other, "2026-07-26T23:00:00Z"),
        ]:
            response = self.client.post("/api/nutrition/entries", headers=headers, json={
                "eaten_at": timestamp,
                "items": [{"food": "Egg", "portion": "1", "calories": 80, "protein_g": 6}],
            })
            self.assertEqual(response.status_code, 201)
        external = self.create_token(owner)
        response = self.client.get(BASE + "/daily?date=2026-07-27", headers=external)
        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.headers["Cache-Control"], "no-store")
        self.assertEqual(response.get_json()["totals"], {"calories": 80, "protein_g": 6})
        self.assertEqual(response.get_json()["entry_count"], 1)
        history = self.client.get(BASE + "/history?start=2026-07-26&end=2026-07-27", headers=external)
        self.assertEqual(history.status_code, 200)
        self.assertEqual(history.get_json()["days"][0]["data_status"], "no_entries")
        self.assertEqual(history.get_json()["days"][1]["entry_count"], 1)
