package auth

import "testing"

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword("example-password")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("example-password", hash) {
		t.Fatal("correct password did not verify")
	}
	if VerifyPassword("wrong-password", hash) {
		t.Fatal("incorrect password verified")
	}
	if VerifyPassword("example-password", "invalid") {
		t.Fatal("malformed hash verified")
	}
}
