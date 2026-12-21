package webpush

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	lib "github.com/SherClockHolmes/webpush-go"
)

func TestSend(t *testing.T) {
	private, public, err := lib.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	browser, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sender := New(public, private, "mailto:ops@example.com")

	status := http.StatusCreated
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" || r.Header.Get("Content-Encoding") != "aes128gcm" {
			t.Errorf("missing VAPID or encryption headers: %v", r.Header)
		}
		if status == http.StatusTemporaryRedirect {
			http.Redirect(w, r, "/elsewhere", status)
			return
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	sub := Subscription{
		Endpoint: server.URL,
		P256dh:   base64.RawURLEncoding.EncodeToString(browser.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}
	send := func() error { return sender.Send(context.Background(), sub, []byte(`{"title":"t"}`)) }

	if err := send(); err != nil {
		t.Fatalf("send: %v", err)
	}
	for _, status = range []int{http.StatusNotFound, http.StatusGone} {
		if err := send(); !errors.Is(err, ErrGone) {
			t.Fatalf("status %d: expected ErrGone, got %v", status, err)
		}
	}
	// A redirect is not followed, so it cannot lead past the endpoint check.
	for _, status = range []int{http.StatusTemporaryRedirect, http.StatusInternalServerError} {
		if err := send(); err == nil || errors.Is(err, ErrGone) {
			t.Fatalf("status %d: expected a delivery error, got %v", status, err)
		}
	}
}

func TestNew_DisabledWithoutKeys(t *testing.T) {
	if New("", "", "") != nil {
		t.Fatal("expected no sender")
	}
}
