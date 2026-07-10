package auth

import "testing"

func TestPasswordHashing(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if hash == "correct horse battery staple" {
		t.Fatal("password stored in plaintext")
	}
	if !CheckPassword(hash, "correct horse battery staple") {
		t.Fatal("correct password rejected")
	}
	if CheckPassword(hash, "wrong") {
		t.Fatal("wrong password accepted")
	}
}

func TestTokenRoundTrip(t *testing.T) {
	raw, hash, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(raw) < len(TokenPrefix)+10 || raw[:len(TokenPrefix)] != TokenPrefix {
		t.Fatalf("bad raw token %q", raw)
	}
	if HashToken(raw) != hash {
		t.Fatal("hash not reproducible from raw token")
	}
	raw2, _, _ := GenerateToken()
	if raw2 == raw {
		t.Fatal("tokens not unique")
	}
}

func TestBearerToken(t *testing.T) {
	cases := map[string]string{
		"Bearer abc123":  "abc123",
		"bearer abc123":  "abc123", // case-insensitive scheme
		"Bearer  spaced": "spaced",
		"":               "",
		"Basic abc":      "",
		"Bearer":         "",
	}
	for in, want := range cases {
		if got := BearerToken(in); got != want {
			t.Errorf("BearerToken(%q)=%q want %q", in, got, want)
		}
	}
}

func TestConstantTimeEqual(t *testing.T) {
	if !ConstantTimeEqual("secret", "secret") {
		t.Fatal("equal secrets reported unequal")
	}
	if ConstantTimeEqual("secret", "secreu") || ConstantTimeEqual("secret", "sec") {
		t.Fatal("unequal secrets reported equal")
	}
}
