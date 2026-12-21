// Package staffnotify tells a washing point's cabinet and worker accounts
// about new online bookings: a feed the apps read, and Web Push.
package staffnotify

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Kind string

const (
	KindRequest Kind = "booking_request" // waiting for staff confirmation
	KindNew     Kind = "booking_new"     // settled in the queue
)

type Event struct {
	ID             uuid.UUID `gorm:"type:uuid;primaryKey"`
	WashingPointID uuid.UUID `gorm:"type:uuid;not null"`
	QueueID        uuid.UUID `gorm:"type:uuid;not null"`
	Kind           Kind      `gorm:"type:varchar(32);not null"`
	CreatedAt      time.Time
}

func (Event) TableName() string { return "staff_notifications" }

type Subscription struct {
	ID        uuid.UUID `gorm:"type:uuid;primaryKey"`
	UserID    uuid.UUID `gorm:"type:uuid;not null"`
	Endpoint  string    `gorm:"type:text;not null"`
	P256dh    string    `gorm:"column:p256dh;type:text;not null"`
	Auth      string    `gorm:"type:text;not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Subscription) TableName() string { return "web_push_subscriptions" }

func (e *Event) BeforeCreate(*gorm.DB) error        { return ensureID(&e.ID) }
func (s *Subscription) BeforeCreate(*gorm.DB) error { return ensureID(&s.ID) }

func ensureID(id *uuid.UUID) error {
	if *id != uuid.Nil {
		return nil
	}
	v, err := uuid.NewV7()
	if err != nil {
		return err
	}
	*id = v
	return nil
}
