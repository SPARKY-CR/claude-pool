package transport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A bare 403 is a WAF/network block, not a dead cookie; only a
// 401 or explicit session-dead evidence is auth-invalid.
func TestAuthInvalidEvidenceMarkers(t *testing.T) {
	for _, body := range []string{
		`{"error":"invalid session"}`, "Session expired",
		`{"type":"authentication_error","message":"unauthorized"}`,
		"please log in", `{"error":"invalid_session"}`,
	} {
		if !AuthInvalidEvidence(body) {
			t.Errorf("AuthInvalidEvidence(%q) = false, want true", body)
		}
	}
	for _, body := range []string{
		"Forbidden", `{"error":"invalid model"}`,
		`{"error":"invalid request: bad parameter"}`,
		"Just a moment... challenge-platform", "",
		"session", "invalid", "expired token for model access",
	} {
		if AuthInvalidEvidence(body) {
			t.Errorf("AuthInvalidEvidence(%q) = true, want false", body)
		}
	}
	if IsAuthInvalid(&Error{Status: 403, Msg: "forbidden"}) {
		t.Fatal("bare 403 classified auth-invalid")
	}
	if !IsAuthInvalid(&Error{Status: 401}) ||
		!IsAuthInvalid(&Error{Status: 403, AuthInvalid: true}) {
		t.Fatal("401 / explicit 403 not auth-invalid")
	}
	if IsAuthInvalid(errors.New("boom")) || IsAuthInvalid(nil) {
		t.Fatal("non-transport error auth-invalid")
	}
	if msg := Diagnose(403, false, ""); strings.Contains(msg, "cookie is invalid") {
		t.Fatalf("bare 403 diagnosis blames cookie: %q", msg)
	}
	if msg := Diagnose(401, false, ""); !strings.Contains(msg, "cookie is invalid") {
		t.Fatalf("401 diagnosis = %q", msg)
	}
}

// End to end through Organizations: status/body -> Error flags.
func TestUpstream403Classification(t *testing.T) {
	cases := []struct {
		status      int
		body        string
		wantAuthInv bool
		wantCF      bool
	}{
		{403, "Forbidden", false, false},
		{403, `{"error":"invalid model"}`, false, false},
		{403, `{"error":"invalid session"}`, true, false},
		{403, "<title>Just a moment...</title> challenge-platform", false, true},
		{401, "whatever", true, false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		t.Setenv("HOME", t.TempDir())
		t.Setenv("CLAUDE_BASE_URL", srv.URL)
		t.Setenv("CLAUDE_IMPERSONATE_URL", "off")
		c, err := New("sessionKey=fake", "")
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		_, err = c.Organizations(context.Background())
		srv.Close()
		var te *Error
		if !errors.As(err, &te) {
			t.Fatalf("%d %q: err = %v", tc.status, tc.body, err)
		}
		if te.AuthInvalid != tc.wantAuthInv || te.CF != tc.wantCF ||
			IsAuthInvalid(err) != tc.wantAuthInv {
			t.Fatalf("%d %q: AuthInvalid=%v CF=%v, want %v/%v",
				tc.status, tc.body, te.AuthInvalid, te.CF, tc.wantAuthInv, tc.wantCF)
		}
	}
}
