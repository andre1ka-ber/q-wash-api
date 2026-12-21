//go:build integration

package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"q-wash-api/internal/platform/webpush"
	"q-wash-api/internal/user"
)

// spyWebPush records web pushes by endpoint and lets a test mark endpoints
// as gone.
type spyWebPush struct {
	mu   sync.Mutex
	sent []sentWebPush
	gone map[string]bool
}

type sentWebPush struct{ Endpoint, Title, Body, Tag string }

func (s *spyWebPush) Send(_ context.Context, sub webpush.Subscription, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone[sub.Endpoint] {
		return webpush.ErrGone
	}
	got := sentWebPush{Endpoint: sub.Endpoint}
	if err := json.Unmarshal(payload, &got); err != nil {
		return err
	}
	got.Endpoint = sub.Endpoint
	s.sent = append(s.sent, got)
	return nil
}

// waitFor returns the pushes once n have arrived, and fails if more do.
func (s *spyWebPush) waitFor(t *testing.T, n int) []sentWebPush {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		got := append([]sentWebPush(nil), s.sent...)
		s.mu.Unlock()
		if len(got) >= n || time.Now().After(deadline) {
			time.Sleep(200 * time.Millisecond)
			s.mu.Lock()
			got = append([]sentWebPush(nil), s.sent...)
			s.sent = nil
			s.mu.Unlock()
			if len(got) != n {
				t.Fatalf("expected %d web push(es), got %d: %+v", n, len(got), got)
			}
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func endpoints(sent []sentWebPush) map[string]bool {
	out := map[string]bool{}
	for _, s := range sent {
		out[s.Endpoint] = true
	}
	return out
}

func subscription(endpoint string) map[string]any {
	return map[string]any{
		"endpoint": endpoint,
		"p256dh":   base64.RawURLEncoding.EncodeToString(make([]byte, 65)),
		"auth":     base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}
}

func feedItems(t *testing.T, r apiResponse) []map[string]any {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("feed: %d (%v)", r.status, r.body)
	}
	raw, _ := r.body["items"].([]any)
	items := make([]map[string]any, len(raw))
	for i, it := range raw {
		items[i] = it.(map[string]any)
	}
	return items
}

func TestStaffNotifications(t *testing.T) {
	env := newTestEnv(t)
	staffPhone := uniquePhone(900)
	env.loginAs(t, staffPhone, user.RoleStaff)
	adminAccess := env.loginAs(t, uniquePhone(901), user.RoleAdmin)
	fx := env.setUpBookingFixture(t, adminAccess, staffPhone)
	staff := fx.staffAccess

	workerPhone := uniquePhone(902)
	env.loginAs(t, workerPhone, user.RoleWorker)
	env.setWashingPointID(t, workerPhone, fx.washingPointID)
	worker := env.reLogin(t, workerPhone)

	customer := env.loginAs(t, uniquePhone(903), "")
	carID := env.createCar(t, customer, "My Car")
	pointPath := "/api/v1/washing-points/" + fx.washingPointID
	feedPath := pointPath + "/notifications"
	const subPath = "/api/v1/me/push-subscriptions"
	const staffEndpoint = "https://fcm.googleapis.com/fcm/send/staff"
	const workerEndpoint = "https://web.push.apple.com/worker"

	book := func(t *testing.T, daysAhead int) string {
		t.Helper()
		r := env.do(t, http.MethodPost, "/api/v1/queue", customer, map[string]any{
			"car_id": carID, "service_id": fx.serviceID, "box_number": 1,
			"price_option_id": fx.priceOptionID, "scheduled_start_at": futureBookingTime(daysAhead),
		})
		if r.status != http.StatusCreated {
			t.Fatalf("book: %d (%v)", r.status, r.body)
		}
		return r.str("id")
	}
	cancel := func(t *testing.T, id string) {
		t.Helper()
		if r := env.do(t, http.MethodPatch, "/api/v1/queue/"+id+"/cancel", customer, nil); r.status != http.StatusOK {
			t.Fatalf("cancel: %d (%v)", r.status, r.body)
		}
	}

	t.Run("subscriptions: roles, endpoint allowlist and keys", func(t *testing.T) {
		if r := env.do(t, http.MethodGet, subPath+"/key", staff, nil); r.status != http.StatusOK || r.str("public_key") == "" {
			t.Fatalf("key: %d (%v)", r.status, r.body)
		}
		for name, access := range map[string]string{"customer": customer, "admin": adminAccess} {
			if r := env.do(t, http.MethodPut, subPath, access, subscription(staffEndpoint)); r.status != http.StatusForbidden {
				t.Fatalf("%s: expected 403, got %d", name, r.status)
			}
		}
		if r := env.do(t, http.MethodPut, subPath, "", subscription(staffEndpoint)); r.status != http.StatusUnauthorized {
			t.Fatalf("anonymous: expected 401, got %d", r.status)
		}
		for _, bad := range []string{
			"http://fcm.googleapis.com/x", "https://127.0.0.1/x", "https://evil.example/x",
			"https://fcm.googleapis.com.evil.example/x", "https://user@fcm.googleapis.com/x",
			"https://fcm.googleapis.com:8443/x", "https://evilpush.apple.com/x",
		} {
			if r := env.do(t, http.MethodPut, subPath, staff, subscription(bad)); r.status != http.StatusBadRequest || errCode(r) != "invalid_endpoint" {
				t.Fatalf("%s: expected 400 invalid_endpoint, got %d (%v)", bad, r.status, r.body)
			}
		}
		noKeys := map[string]any{"endpoint": staffEndpoint, "p256dh": "short", "auth": "short"}
		if r := env.do(t, http.MethodPut, subPath, staff, noKeys); r.status != http.StatusBadRequest || errCode(r) != "invalid_keys" {
			t.Fatalf("bad keys: expected 400, got %d (%v)", r.status, r.body)
		}
		for access, endpoint := range map[string]string{staff: staffEndpoint, worker: workerEndpoint} {
			if r := env.do(t, http.MethodPut, subPath, access, subscription(endpoint)); r.status != http.StatusNoContent {
				t.Fatalf("subscribe: %d (%v)", r.status, r.body)
			}
		}
	})

	var autoID string
	t.Run("auto-confirmed booking: feed for both, push to both", func(t *testing.T) {
		autoID = book(t, 2)
		for _, access := range []string{staff, worker} {
			items := feedItems(t, env.do(t, http.MethodGet, feedPath, access, nil))
			if len(items) != 1 || items[0]["kind"] != "booking_new" || items[0]["queue_id"] != autoID {
				t.Fatalf("feed: %v", items)
			}
			it := items[0]
			if it["ticket"] != "A-11" || it["car_name"] != "My Car" || it["service_name"] == "" || it["booking_status"] != "queue" {
				t.Fatalf("item: %v", it)
			}
			if _, leaked := it["client_phone"]; leaked {
				t.Fatalf("feed must not carry the phone: %v", it)
			}
		}
		got := env.web.waitFor(t, 2)
		if e := endpoints(got); !e[staffEndpoint] || !e[workerEndpoint] {
			t.Fatalf("recipients: %+v", got)
		}
		if got[0].Title != "Новая запись" || got[0].Tag != autoID || !strings.Contains(got[0].Body, "A-11") {
			t.Fatalf("payload: %+v", got[0])
		}
		cancel(t, autoID)
	})

	t.Run("pending: request goes to the cabinet only; confirming reaches the worker only", func(t *testing.T) {
		if r := env.do(t, http.MethodPatch, pointPath, staff, map[string]any{"require_confirmation": true}); r.status != http.StatusOK {
			t.Fatalf("enable confirmation: %d (%v)", r.status, r.body)
		}
		id := book(t, 3)
		got := env.web.waitFor(t, 1)
		if got[0].Endpoint != staffEndpoint || got[0].Title != "Запись ждёт подтверждения" {
			t.Fatalf("request push: %+v", got)
		}
		if items := feedItems(t, env.do(t, http.MethodGet, feedPath, staff, nil)); items[0]["kind"] != "booking_request" || items[0]["queue_id"] != id {
			t.Fatalf("staff feed: %v", items)
		}
		for _, it := range feedItems(t, env.do(t, http.MethodGet, feedPath, worker, nil)) {
			if it["queue_id"] == id {
				t.Fatalf("worker must not see a pending request: %v", it)
			}
		}

		if r := env.do(t, http.MethodPatch, "/api/v1/queue/"+id+"/confirm", staff, nil); r.status != http.StatusOK {
			t.Fatalf("confirm: %d (%v)", r.status, r.body)
		}
		if got := env.web.waitFor(t, 1); got[0].Endpoint != workerEndpoint {
			t.Fatalf("confirm push: %+v", got)
		}
		if items := feedItems(t, env.do(t, http.MethodGet, feedPath, worker, nil)); items[0]["queue_id"] != id {
			t.Fatalf("worker feed: %v", items)
		}
		cancel(t, id)
	})

	t.Run("walk-ins are silent", func(t *testing.T) {
		before := len(feedItems(t, env.do(t, http.MethodGet, feedPath, staff, nil)))
		r := env.do(t, http.MethodPost, pointPath+"/queue/manual", staff, map[string]any{
			"service_id": fx.serviceID, "price_option_id": fx.priceOptionID, "box_number": 1,
			"scheduled_start_at": futureBookingTime(4), "car_name": "Camry",
			"client_phone": uniquePhone(904), "client_name": "Walk In",
		})
		if r.status != http.StatusCreated {
			t.Fatalf("manual: %d (%v)", r.status, r.body)
		}
		if after := len(feedItems(t, env.do(t, http.MethodGet, feedPath, staff, nil))); after != before {
			t.Fatalf("manual booking added to the feed: %d -> %d", before, after)
		}
		env.web.waitFor(t, 0)
	})

	t.Run("RBAC: customers and other points cannot read the feed", func(t *testing.T) {
		if r := env.do(t, http.MethodGet, feedPath, customer, nil); r.status != http.StatusForbidden {
			t.Fatalf("customer: expected 403, got %d", r.status)
		}
		otherPhone := uniquePhone(905)
		env.loginAs(t, otherPhone, user.RoleStaff)
		other := env.setUpBookingFixture(t, adminAccess, otherPhone)
		if r := env.do(t, http.MethodGet, feedPath, other.staffAccess, nil); r.status != http.StatusNotFound {
			t.Fatalf("other point: expected 404, got %d", r.status)
		}
	})

	t.Run("gone, unsubscribed and logged-out browsers stop receiving", func(t *testing.T) {
		if r := env.do(t, http.MethodPatch, pointPath, staff, map[string]any{"require_confirmation": false}); r.status != http.StatusOK {
			t.Fatalf("disable confirmation: %d", r.status)
		}
		count := func() (n int64) {
			env.db.Table("web_push_subscriptions").Count(&n)
			return n
		}
		env.web.gone = map[string]bool{workerEndpoint: true}
		id := book(t, 5)
		if got := env.web.waitFor(t, 1); got[0].Endpoint != staffEndpoint {
			t.Fatalf("push: %+v", got)
		}
		if n := count(); n != 1 {
			t.Fatalf("gone subscription should be deleted, have %d", n)
		}
		cancel(t, id)

		// Another account cannot remove it.
		if r := env.do(t, http.MethodDelete, subPath, worker, map[string]any{"endpoint": staffEndpoint}); r.status != http.StatusNoContent || count() != 1 {
			t.Fatalf("foreign delete: %d, have %d", r.status, count())
		}
		if r := env.do(t, http.MethodPost, "/api/v1/auth/logout", staff, map[string]any{}); r.status >= 300 {
			t.Fatalf("logout everywhere: %d (%v)", r.status, r.body)
		}
		if n := count(); n != 0 {
			t.Fatalf("logout everywhere should drop subscriptions, have %d", n)
		}
	})
}
