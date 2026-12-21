// Package webpush sends Web Push (VAPID) messages to browser subscriptions.
// It mirrors internal/platform/push: callers depend on Sender, tests pass a
// fake, and a nil Sender from New means push is not configured.
package webpush

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	lib "github.com/SherClockHolmes/webpush-go"
)

// Subscription is what the browser's PushManager hands out.
type Subscription struct {
	Endpoint string
	P256dh   string
	Auth     string
}

// ErrGone means the push service no longer knows the subscription; the
// caller should forget it.
var ErrGone = errors.New("webpush: subscription is gone")

type Sender interface {
	Send(ctx context.Context, sub Subscription, payload []byte) error
}

// ttl is how long the push service keeps a message for an offline device.
const ttl = 4 * time.Hour

type vapid struct {
	publicKey, privateKey, subject string
	client                         *http.Client
}

// New returns a sender for the given VAPID keys, or nil when they are unset.
func New(publicKey, privateKey, subject string) Sender {
	if publicKey == "" || privateKey == "" || subject == "" {
		slog.Warn("web push disabled: VAPID_PUBLIC_KEY / VAPID_PRIVATE_KEY / VAPID_SUBJECT not configured")
		return nil
	}
	return &vapid{
		publicKey:  publicKey,
		privateKey: privateKey,
		// The library adds "mailto:" itself to anything that is not https.
		subject: strings.TrimPrefix(subject, "mailto:"),
		client: &http.Client{
			Timeout: 10 * time.Second,
			// The endpoint host is checked before it is stored; a redirect
			// would get around that check.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (v *vapid) Send(ctx context.Context, sub Subscription, payload []byte) error {
	resp, err := lib.SendNotificationWithContext(ctx, payload,
		&lib.Subscription{Endpoint: sub.Endpoint, Keys: lib.Keys{P256dh: sub.P256dh, Auth: sub.Auth}},
		&lib.Options{
			HTTPClient:      v.client,
			Subscriber:      v.subject,
			VAPIDPublicKey:  v.publicKey,
			VAPIDPrivateKey: v.privateKey,
			TTL:             int(ttl.Seconds()),
			Urgency:         lib.UrgencyHigh,
		})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return ErrGone
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("webpush: push service answered %d: %s", resp.StatusCode, body)
}
