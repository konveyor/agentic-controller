package redaction

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRedactorMasksLongestFirstAndConcurrentAdds(t *testing.T) {
	r := New("abcdefgh", "abcdefgh-and-more-12345")
	if got := r.String("x abcdefgh-and-more-12345 y abcdefgh"); got != "x [redacted] y [redacted]" {
		t.Fatalf("got %q", got)
	}
	r.Add("later-secret")
	if got := r.String("later-secret"); got != Marker {
		t.Fatalf("late secret not redacted: %q", got)
	}
	var nilR *Redactor
	if nilR.String("x") != "x" || string(nilR.Bytes([]byte("x"))) != "x" {
		t.Fatal("nil redactor is not a no-op")
	}
}

// A multi-line secret (a PEM key, a settings file) must not change the
// line count of the text it is redacted from.
func TestRedactorIsLinePreserving(t *testing.T) {
	secret := "-----BEGIN KEY-----\nAAAAsecretline1\nBBBBsecretline2\n-----END KEY-----"
	r := New(secret)
	in := "before\n" + secret + "\nafter\n"
	out := r.String(in)
	if strings.Count(out, "\n") != strings.Count(in, "\n") {
		t.Fatalf("line count changed: %q", out)
	}
	if strings.Contains(out, "secretline") {
		t.Fatalf("secret leaked: %q", out)
	}
}

func TestRedactorFrameStaysValidJSON(t *testing.T) {
	secret := "pa\"ss\nword-1234"
	r := New(secret)
	frame, _ := json.Marshal(map[string]any{"text": "the key is " + secret})
	out := r.Frame(frame)
	if !json.Valid(out) {
		t.Fatalf("redacted frame is not JSON: %s", out)
	}
	if strings.Contains(string(out), "word-1234") {
		t.Fatalf("secret leaked: %s", out)
	}
	clean := []byte(`{"a":1}`)
	if got := r.Frame(clean); string(got) != string(clean) {
		t.Fatalf("clean frame changed: %s", got)
	}
}

// A multi-line JSON credential must not register its "{" and "}" lines:
// that would mask every brace in every frame.
func TestMultiLineSecretSkipsShortLines(t *testing.T) {
	r := New("{\n  \"private_key\": \"abcdefghijklmnop\"\n}")
	frame := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{}}`)
	if got := r.Frame(frame); string(got) != string(frame) {
		t.Fatalf("braces were redacted: %s", got)
	}
	if got := r.String(`x "private_key": "abcdefghijklmnop" y`); got != "x "+Marker+" y" {
		t.Fatalf("secret line not redacted: %s", got)
	}
}
