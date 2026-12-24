package transport

import "testing"

func TestEmailAccountNameAndMask(t *testing.T) {
	if got := AccountNameForEmail(" Alice.Smith+Tag@Example.COM "); got != "alice_smith_tag_example_com" {
		t.Fatalf("name=%q", got)
	}
	if got := MaskEmail("alice@example.com"); got != "a***@example.com" {
		t.Fatalf("mask=%q", got)
	}
	if NormalizeEmail("not-an-email") != "" {
		t.Fatal("invalid email accepted")
	}
	if got := ParseBootstrapEmail([]byte(`{"account":{"email_address":"Bob@Example.com"}}`)); got != "bob@example.com" {
		t.Fatalf("bootstrap email=%q", got)
	}
}
