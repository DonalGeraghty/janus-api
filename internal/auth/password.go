// Package auth contains password hashing and legacy hash verification.
package auth

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/crypto/scrypt"
)

// HashPassword generates a salted scrypt hash in Janus's persisted format.
func HashPassword(password string) (string, error) {
	salt := strings.ReplaceAll(uuid.NewString(), "-", "")
	hash, err := scrypt.Key([]byte(password), []byte(salt), 32768, 8, 1, 64)
	if err != nil {
		return "", err
	}
	return "scrypt:32768:8:1$" + salt + "$" + hex.EncodeToString(hash), nil
}

// VerifyPassword checks a persisted scrypt or legacy PBKDF2 hash.
func VerifyPassword(password, hash string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 3 || len(parts[1]) > 128 {
		return false
	}
	expected, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	var actual []byte
	switch method := strings.Split(parts[0], ":"); method[0] {
	case "scrypt":
		if len(method) != 4 || len(expected) != 64 {
			return false
		}
		n, nErr := strconv.Atoi(method[1])
		r, rErr := strconv.Atoi(method[2])
		p, pErr := strconv.Atoi(method[3])
		if nErr != nil || rErr != nil || pErr != nil || n < 2 || n > 65536 || r < 1 || r > 8 || p < 1 || p > 2 {
			return false
		}
		actual, err = scrypt.Key([]byte(password), []byte(parts[1]), n, r, p, 64)
	case "pbkdf2":
		if len(method) != 3 || method[1] != "sha256" || len(expected) != 32 {
			return false
		}
		iterations, parseErr := strconv.Atoi(method[2])
		if parseErr != nil || iterations < 1 || iterations > 2000000 {
			return false
		}
		actual, err = pbkdf2.Key(sha256.New, password, []byte(parts[1]), iterations, 32)
	default:
		return false
	}
	return err == nil && subtle.ConstantTimeCompare(actual, expected) == 1
}
