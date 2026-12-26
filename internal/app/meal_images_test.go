package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testMealImage(t *testing.T, width int) object {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, width, 2))); err != nil {
		t.Fatal(err)
	}
	return object{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString(data.Bytes())}
}

func TestMealImageValidation(t *testing.T) {
	good := testMealImage(t, 2)
	images, err := mealImages([]object{good})
	if err != nil || len(images) != 1 || images[0].mime != "image/jpeg" {
		t.Fatalf("valid image not normalized: %v", err)
	}
	for name, input := range map[string]any{
		"wrong shape":    "image",
		"too many":       []object{good, good, good, good},
		"invalid base64": []object{{"type": "image", "mime_type": "image/png", "data": "!"}},
		"mislabeled":     []object{{"type": "image", "mime_type": "image/jpeg", "data": good["data"]}},
		"too wide":       []object{testMealImage(t, 2049)},
		"too large":      []object{{"type": "image", "mime_type": "image/png", "data": strings.Repeat("A", base64.StdEncoding.EncodedLen(maxMealImageBytes)+4)}},
		"not an image":   []object{{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("not an image"))}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := mealImages(input); err == nil {
				t.Fatal("invalid image accepted")
			}
		})
	}
	if modelSupportsVision("openai", "custom-unverified-model") {
		t.Fatal("unknown model should not allow images")
	}
	if !modelSupportsVision("mistral", "mistral-small-2603") {
		t.Fatal("known vision model should allow images")
	}
}

func TestMealImageRequestValidation(t *testing.T) {
	s := testServer(&database{})
	for _, tc := range []struct {
		body      string
		code      int
		errorCode string
	}{
		{`{"message":"food","attachments":[{"type":"image","mime_type":"image/png","data":"invalid!"}]}`, 400, "invalid_attachments"},
		{`{"message":"food"} {}`, 400, "invalid_request"},
		{`{"message":"` + strings.Repeat("a", maxMealRequestBytes) + `"}`, 413, "request_too_large"},
		{`{"message":"food","history":[{"role":"user","content":"meal","attachments":[]},{"role":"assistant","content":"estimate"}]}`, 400, "invalid_history"},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/nutrition/conversation", strings.NewReader(tc.body))
		s.mealAnalysis(w, r, identity{})
		if w.Code != tc.code || responseJSON(t, w)["error"] != tc.errorCode {
			t.Fatalf("unexpected validation response: %d %s", w.Code, w.Body)
		}
	}
}

func TestMealVisionProviderPayloads(t *testing.T) {
	images, err := mealImages([]object{testMealImage(t, 2)})
	if err != nil {
		t.Fatal(err)
	}
	history := []object{{"role": "user", "content": "previous"}, {"role": "assistant", "content": "estimate"}}
	analysis := object{"items": sampleMeal()["items"], "total_calories": 2, "total_protein_g": 0, "confidence": "high", "assumptions": []string{}, "needs_clarification": false, "clarification_question": ""}
	resultJSON, _ := json.Marshal(analysis)
	for _, provider := range []string{"openai", "anthropic", "mistral"} {
		t.Run(provider, func(t *testing.T) {
			s := testServer(&database{})
			s.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
				var payload object
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				var messages []object
				var response object
				switch provider {
				case "openai":
					messages = objects(payload["input"])
					if payload["store"] != false {
						t.Fatal("storage enabled")
					}
					response = object{"output": []object{{"content": []object{{"type": "output_text", "text": string(resultJSON)}}}}}
				case "anthropic":
					messages = objects(payload["messages"])
					response = object{"content": []object{{"type": "text", "text": string(resultJSON)}}}
				case "mistral":
					messages = objects(payload["messages"])
					response = object{"choices": []object{{"message": object{"content": string(resultJSON)}}}}
				}
				offset := len(messages) - 3
				if offset < 0 || messages[offset]["content"] != "previous" || messages[offset+1]["content"] != "estimate" {
					t.Fatal("text history changed")
				}
				blocks := objects(messages[len(messages)-1]["content"])
				if len(blocks) != 2 || blocks[1]["text"] != "look at this" {
					t.Fatal("missing image or prompt")
				}
				switch provider {
				case "openai":
					if blocks[0]["type"] != "input_image" || blocks[1]["type"] != "input_text" || blocks[0]["image_url"] != "data:image/jpeg;base64,"+images[0].data {
						t.Fatal("invalid OpenAI image block")
					}
				case "anthropic":
					source := obj(blocks[0]["source"])
					if blocks[0]["type"] != "image" || source["type"] != "base64" || source["media_type"] != "image/jpeg" || source["data"] != images[0].data || blocks[1]["type"] != "text" {
						t.Fatal("invalid Anthropic image block")
					}
				case "mistral":
					if blocks[0]["type"] != "image_url" || blocks[0]["image_url"] != "data:image/jpeg;base64,"+images[0].data || blocks[1]["type"] != "text" {
						t.Fatal("invalid Mistral image block")
					}
				}
				encoded, err := json.Marshal(response)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(encoded)), Header: make(http.Header)}, err
			})}
			result, err := s.requestMeal(t.Context(), "example@example.test", provider, providerDefault(provider), "test-key", "system", append(history, mealUserMessage(provider, "look at this", images)))
			if err != nil || result["total_calories"] != 116 {
				t.Fatalf("unexpected analysis: %v", err)
			}
		})
	}
}
