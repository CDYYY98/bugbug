package main

import "testing"

func TestParseMailCredentials(t *testing.T) {
	input := "User@example.com----password-1----client-1----refresh-1\n" +
		"user@example.com----password-2----client-2----refresh-2\n" +
		"second@example.com----password-3----client-3----refresh----with----separator"

	credentials, err := ParseMailCredentials(input)
	if err != nil {
		t.Fatalf("ParseMailCredentials() error = %v", err)
	}
	if len(credentials) != 2 {
		t.Fatalf("len(credentials) = %d, want 2", len(credentials))
	}
	if credentials[0].Email != "User@example.com" {
		t.Fatalf("first email = %q", credentials[0].Email)
	}
	if credentials[1].RefreshToken != "refresh----with----separator" {
		t.Fatalf("refresh token separator was not preserved")
	}
}

func TestParseMailCredentialsRejectsInvalidLine(t *testing.T) {
	if _, err := ParseMailCredentials("invalid@example.com----missing-fields"); err == nil {
		t.Fatal("ParseMailCredentials() accepted an invalid line")
	}
}
