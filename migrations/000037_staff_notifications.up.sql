-- Feed of new-booking events for a washing point's cabinet and worker apps.
-- Separate from notifications, which is per customer.
CREATE TABLE staff_notifications (
    id                uuid PRIMARY KEY,
    washing_point_id  uuid NOT NULL REFERENCES washing_points (id) ON DELETE CASCADE,
    queue_id          uuid NOT NULL REFERENCES queue (id) ON DELETE CASCADE,
    kind              varchar(32) NOT NULL CHECK (kind IN ('booking_request', 'booking_new')),
    created_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (queue_id, kind)
);

CREATE INDEX idx_staff_notifications_point ON staff_notifications (washing_point_id, created_at DESC);

-- Browser (Web Push) subscriptions of staff and worker accounts.
CREATE TABLE web_push_subscriptions (
    id          uuid PRIMARY KEY,
    user_id     uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    endpoint    text NOT NULL UNIQUE,
    p256dh      text NOT NULL,
    auth        text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_web_push_subscriptions_user_id ON web_push_subscriptions (user_id);
