//go:build integration

package integration

import (
	"net/http"
	"testing"
	"time"

	"q-wash-api/internal/user"
)

func TestBooking_ServerPicksTheBox(t *testing.T) {
	env := newTestEnv(t)
	staffPhone := uniquePhone(240)
	env.loginAs(t, staffPhone, user.RoleStaff)
	adminAccess := env.loginAs(t, uniquePhone(241), user.RoleAdmin)
	fx := env.setUpBookingFixture(t, adminAccess, staffPhone)

	if r := env.do(t, http.MethodPatch, "/api/v1/washing-points/"+fx.washingPointID, fx.staffAccess, map[string]any{"boxes_count": 2}); r.status != http.StatusOK {
		t.Fatalf("set boxes_count: expected 200, got %d (%v)", r.status, r.body)
	}

	base, err := time.Parse(time.RFC3339, futureBookingTime(6))
	if err != nil {
		t.Fatal(err)
	}
	at := func(minutes int) string { return base.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339) }

	customer := func(seed int64) (access, carID string) {
		access = env.loginAs(t, uniquePhone(seed), "")
		return access, env.createCar(t, access, "Car")
	}
	// book sends no box_number unless box is non-nil.
	book := func(seed int64, start string, box *int) apiResponse {
		access, carID := customer(seed)
		body := map[string]any{
			"car_id": carID, "service_id": fx.serviceID, "price_option_id": fx.priceOptionID, "scheduled_start_at": start,
		}
		if box != nil {
			body["box_number"] = *box
		}
		return env.do(t, http.MethodPost, "/api/v1/queue", access, body)
	}
	errCode := func(resp apiResponse) string {
		e, _ := resp.body["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	wantBox := func(t *testing.T, resp apiResponse, box float64) {
		t.Helper()
		if resp.status != http.StatusCreated || resp.body["box_number"] != box {
			t.Fatalf("expected 201 in box %v, got %d (%v)", box, resp.status, resp.body)
		}
	}

	t.Run("first booking on an empty point takes box 1", func(t *testing.T) {
		wantBox(t, book(242, at(0), nil), 1)
	})
	t.Run("a booking right after it packs into the same box", func(t *testing.T) {
		wantBox(t, book(243, at(30), nil), 1)
	})
	t.Run("an overlapping booking goes to the other box", func(t *testing.T) {
		wantBox(t, book(244, at(0), nil), 2)
	})
	t.Run("no box free gives slot_unavailable", func(t *testing.T) {
		resp := book(245, at(15), nil)
		if resp.status != http.StatusConflict || errCode(resp) != "slot_unavailable" {
			t.Fatalf("expected 409 slot_unavailable, got %d (%v)", resp.status, resp.body)
		}
	})
	t.Run("an explicit box is still honoured", func(t *testing.T) {
		two := 2
		wantBox(t, book(246, at(240), &two), 2)
	})
	t.Run("an explicit box that is out of range is still rejected", func(t *testing.T) {
		bad := 3
		resp := book(247, at(300), &bad)
		if resp.status != http.StatusBadRequest || errCode(resp) != "invalid_box_number" {
			t.Fatalf("expected 400 invalid_box_number, got %d (%v)", resp.status, resp.body)
		}
	})
}
