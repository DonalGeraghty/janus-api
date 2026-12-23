package main

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
)

type cloudServices struct {
	mu  sync.Mutex
	kms *kms.KeyManagementClient
}

func (c *cloudServices) close() {
	if c.kms != nil {
		_ = c.kms.Close()
	}
}

func (c *cloudServices) keyClient(ctx context.Context) (*kms.KeyManagementClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kms == nil {
		client, err := kms.NewKeyManagementClient(ctx)
		if err != nil {
			return nil, err
		}
		c.kms = client
	}
	return c.kms, nil
}

func credentialAAD(email, provider string, version int) ([]byte, error) {
	switch {
	case version == 1 && provider == "openai":
		return []byte("janus-gate:openai-key:" + email), nil
	case version == 2:
		return []byte("janus-gate:api-key:v2:" + email + ":" + provider), nil
	default:
		return nil, errors.New("invalid credential version")
	}
}

func (c *cloudServices) credential(ctx context.Context, email, provider string, version int, value string, encrypt bool) (string, error) {
	name := env("AI_KMS_KEY_NAME", os.Getenv("OPENAI_KMS_KEY_NAME"))
	if name == "" || c == nil {
		return "", errors.New("KMS unavailable")
	}
	aad, err := credentialAAD(email, provider, version)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, err := c.keyClient(ctx)
	if err != nil {
		return "", err
	}
	if encrypt {
		result, err := client.Encrypt(ctx, &kmspb.EncryptRequest{
			Name: name, Plaintext: []byte(value), AdditionalAuthenticatedData: aad,
		})
		if err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(result.Ciphertext), nil
	}
	ciphertext, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil {
		return "", err
	}
	result, err := client.Decrypt(ctx, &kmspb.DecryptRequest{
		Name: name, Ciphertext: ciphertext, AdditionalAuthenticatedData: aad,
	})
	if err != nil {
		return "", err
	}
	if !utf8.Valid(result.Plaintext) {
		return "", errors.New("invalid credential encoding")
	}
	return string(result.Plaintext), nil
}
