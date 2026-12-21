package staffnotify

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"q-wash-api/internal/apperror"
	"q-wash-api/internal/httputil"
	"q-wash-api/internal/queue"
	"q-wash-api/internal/user"
)

const feedLimit = 50

type Handler struct {
	repo      *Repository
	queueRepo *queue.Repository
	summaries Summarizer
	publicKey string // empty: web push is not configured
}

func NewHandler(repo *Repository, queueRepo *queue.Repository, summaries Summarizer, publicKey string) *Handler {
	return &Handler{repo: repo, queueRepo: queueRepo, summaries: summaries, publicKey: publicKey}
}

// RegisterRoutes mounts the feed and the caller's push subscriptions. Both
// are for staff and worker accounts only.
func (h *Handler) RegisterRoutes(r chi.Router, middlewares ...func(http.Handler) http.Handler) {
	r.Route("/washing-points/{id}/notifications", func(n chi.Router) {
		n.With(middlewares...).Get("/", h.feed)
	})
	r.Route("/me/push-subscriptions", func(p chi.Router) {
		p.Use(middlewares...)
		p.Get("/key", h.key)
		p.Put("/", h.subscribe)
		p.Delete("/", h.unsubscribe)
	})
}

type feedItem struct {
	ID               string    `json:"id"`
	Kind             Kind      `json:"kind"`
	CreatedAt        time.Time `json:"created_at"`
	QueueID          string    `json:"queue_id"`
	BookingStatus    string    `json:"booking_status"`
	Ticket           string    `json:"ticket"`
	CarName          string    `json:"car_name"`
	ServiceName      string    `json:"service_name"`
	ScheduledStartAt time.Time `json:"scheduled_start_at"`
	BoxNumber        int       `json:"box_number"`
	Source           string    `json:"source"`
}

func (h *Handler) feed(w http.ResponseWriter, r *http.Request) {
	authUser, ok := httputil.AuthUser(w, r)
	if !ok {
		return
	}
	washingPointID, err := httputil.ParseUUIDParam(r, "id")
	if err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	if !authUser.OwnsWashingPoint(washingPointID) {
		httputil.WriteError(w, r, apperror.NotFound("washing_point_not_found", "washing point not found"))
		return
	}
	var only Kind
	if authUser.Role == string(user.RoleWorker) {
		only = KindNew
	}
	events, err := h.repo.ListEvents(r.Context(), washingPointID, only, feedLimit)
	if err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	ids := make([]uuid.UUID, len(events))
	for i, e := range events {
		ids[i] = e.QueueID
	}
	rows, err := h.queueRepo.FindByIDs(r.Context(), ids)
	if err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	summaries, err := h.summaries.BookingSummaries(r.Context(), washingPointID, rows)
	if err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	byID := make(map[uuid.UUID]queue.Queue, len(rows))
	for _, q := range rows {
		byID[q.ID] = q
	}

	items := make([]feedItem, 0, len(events))
	for _, e := range events {
		q, ok := byID[e.QueueID]
		if !ok {
			continue
		}
		sum := summaries[q.ID]
		items = append(items, feedItem{
			ID:               e.ID.String(),
			Kind:             e.Kind,
			CreatedAt:        e.CreatedAt,
			QueueID:          q.ID.String(),
			BookingStatus:    string(q.Status),
			Ticket:           sum.Ticket,
			CarName:          sum.CarName,
			ServiceName:      sum.ServiceName,
			ScheduledStartAt: q.ScheduledStartAt,
			BoxNumber:        q.BoxNumber,
			Source:           string(q.Source),
		})
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) key(w http.ResponseWriter, r *http.Request) {
	if h.publicKey == "" {
		httputil.WriteError(w, r, apperror.NotFound("push_disabled", "push notifications are not configured"))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]string{"public_key": h.publicKey})
}

type subscribeRequest struct {
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
}

func (h *Handler) subscribe(w http.ResponseWriter, r *http.Request) {
	authUser, ok := httputil.AuthUser(w, r)
	if !ok {
		return
	}
	var req subscribeRequest
	if err := httputil.DecodeJSON(r, &req); err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	if !validEndpoint(req.Endpoint) {
		httputil.WriteError(w, r, apperror.BadRequest("invalid_endpoint", "endpoint is not a supported push service URL"))
		return
	}
	if !validKey(req.P256dh, 65) || !validKey(req.Auth, 16) {
		httputil.WriteError(w, r, apperror.BadRequest("invalid_keys", "p256dh and auth must be the subscription's keys"))
		return
	}
	err := h.repo.UpsertSubscription(r.Context(), &Subscription{
		UserID: authUser.ID, Endpoint: req.Endpoint, P256dh: req.P256dh, Auth: req.Auth,
	})
	if err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) unsubscribe(w http.ResponseWriter, r *http.Request) {
	authUser, ok := httputil.AuthUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := httputil.DecodeJSON(r, &req); err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	if err := h.repo.DeleteOwned(r.Context(), authUser.ID, req.Endpoint); err != nil {
		httputil.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pushHosts are the browser push services the server is willing to POST to.
// The endpoint comes from the client, so anything else is refused (SSRF). A
// leading dot matches any subdomain.
var pushHosts = []string{
	"fcm.googleapis.com",         // Chrome, Edge on Android, Samsung Internet
	".push.apple.com",            // Safari
	".push.services.mozilla.com", // Firefox
	".notify.windows.com",        // Edge on Windows
}

const maxEndpointLen = 2048

func validEndpoint(raw string) bool {
	if len(raw) > maxEndpointLen {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range pushHosts {
		if host == allowed || (strings.HasPrefix(allowed, ".") && strings.HasSuffix(host, allowed)) {
			return true
		}
	}
	return false
}

// validKey checks a subscription key is base64 (either alphabet, padded or
// not) of the expected size.
func validKey(s string, size int) bool {
	s = strings.TrimRight(s, "=")
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(s)
	}
	return err == nil && len(b) == size
}
