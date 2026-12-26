package app

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	_ "image/png"
)

const (
	maxMealImages         = 3
	maxMealImageBytes     = 2 << 20
	maxMealImageDimension = 2048
	maxMealRequestBytes   = 9 << 20 // base64 overhead plus text history
)

type mealImage struct {
	mime string
	data string
}

// Decode and re-encode bounded images before sending them to the provider.
// This strips embedded metadata and rejects incomplete or mislabeled images.
func mealImages(value any) ([]mealImage, error) {
	entries := array(value)
	if entries == nil || len(entries) > maxMealImages {
		return nil, errors.New("Attach up to three images")
	}
	result := make([]mealImage, 0, len(entries))
	for _, entry := range entries {
		item := obj(entry)
		mime, encoded := str(item["mime_type"]), str(item["data"])
		if len(item) != 3 || item["type"] != "image" || (mime != "image/jpeg" && mime != "image/png") {
			return nil, errors.New("Attachments must be JPEG or PNG images")
		}
		if len(encoded) > base64.StdEncoding.EncodedLen(maxMealImageBytes) {
			return nil, errors.New("Each image must be at most 2 MB")
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(raw) == 0 || len(raw) > maxMealImageBytes {
			return nil, errors.New("Invalid image data or image exceeds 2 MB")
		}
		config, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || (format == "jpeg" && mime != "image/jpeg") || (format == "png" && mime != "image/png") ||
			(format != "jpeg" && format != "png") || config.Width < 1 || config.Height < 1 ||
			config.Width > maxMealImageDimension || config.Height > maxMealImageDimension {
			return nil, errors.New("Invalid image or image dimensions exceed 2048 pixels")
		}
		img, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, errors.New("Invalid image data")
		}
		var clean bytes.Buffer
		if err := jpeg.Encode(&clean, img, &jpeg.Options{Quality: 85}); err != nil || clean.Len() > maxMealImageBytes {
			return nil, errors.New("Image could not be normalized within 2 MB")
		}
		result = append(result, mealImage{"image/jpeg", base64.StdEncoding.EncodeToString(clean.Bytes())})
	}
	return result, nil
}

func modelSupportsVision(provider, model string) bool {
	for _, entry := range objects(providerInfo(provider)["models"]) {
		if entry["id"] == model {
			return flag(obj(entry["capabilities"])["vision"])
		}
	}
	return false
}

// Only the new user message has image content; previous turns are plain text.
func mealUserMessage(provider, message string, images []mealImage) object {
	if len(images) == 0 {
		return object{"role": "user", "content": message}
	}
	blocks := make([]object, 0, len(images)+1)
	for _, img := range images {
		dataURL := "data:" + img.mime + ";base64," + img.data
		switch provider {
		case "openai":
			blocks = append(blocks, object{"type": "input_image", "image_url": dataURL})
		case "anthropic":
			blocks = append(blocks, object{"type": "image", "source": object{"type": "base64", "media_type": img.mime, "data": img.data}})
		case "mistral":
			blocks = append(blocks, object{"type": "image_url", "image_url": dataURL})
		}
	}
	textType := "text"
	if provider == "openai" {
		textType = "input_text"
	}
	blocks = append(blocks, object{"type": textType, "text": message})
	return object{"role": "user", "content": blocks}
}
