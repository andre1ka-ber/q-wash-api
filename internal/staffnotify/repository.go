package staffnotify

import (
	"context"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"q-wash-api/internal/apperror"
	"q-wash-api/internal/user"
)

type Repository struct {
	db *gorm.DB
}

func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// CreateOnce inserts an event unless the booking already has one of that
// kind, and reports whether it did.
func (r *Repository) CreateOnce(ctx context.Context, e *Event) (bool, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(e)
	if res.Error != nil {
		return false, apperror.Internal(res.Error)
	}
	return res.RowsAffected == 1, nil
}

// ListEvents returns a point's newest events, optionally of one kind only.
func (r *Repository) ListEvents(ctx context.Context, washingPointID uuid.UUID, only Kind, limit int) ([]Event, error) {
	q := r.db.WithContext(ctx).Where("washing_point_id = ?", washingPointID)
	if only != "" {
		q = q.Where("kind = ?", only)
	}
	var events []Event
	if err := q.Order("created_at DESC, id DESC").Limit(limit).Find(&events).Error; err != nil {
		return nil, apperror.Internal(err)
	}
	return events, nil
}

// maxSubscriptions bounds how many browsers one account can receive on.
const maxSubscriptions = 10

// UpsertSubscription registers a browser for userID. A known endpoint (the
// same browser, maybe under another account) moves to the caller.
func (r *Repository) UpsertSubscription(ctx context.Context, s *Subscription) error {
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "endpoint"}},
		DoUpdates: clause.AssignmentColumns([]string{"user_id", "p256dh", "auth", "updated_at"}),
	}).Create(s).Error
	if err != nil {
		return apperror.Internal(err)
	}
	// Keep only the most recently registered ones.
	err = r.db.WithContext(ctx).Exec(`DELETE FROM web_push_subscriptions WHERE user_id = ? AND id NOT IN (
		SELECT id FROM web_push_subscriptions WHERE user_id = ? ORDER BY updated_at DESC LIMIT ?)`,
		s.UserID, s.UserID, maxSubscriptions).Error
	if err != nil {
		return apperror.Internal(err)
	}
	return nil
}

// DeleteOwned removes the caller's own subscription; unknown ones are a no-op.
func (r *Repository) DeleteOwned(ctx context.Context, userID uuid.UUID, endpoint string) error {
	if err := r.db.WithContext(ctx).Where("user_id = ? AND endpoint = ?", userID, endpoint).Delete(&Subscription{}).Error; err != nil {
		return apperror.Internal(err)
	}
	return nil
}

// Delete drops a subscription the push service reported as gone.
func (r *Repository) Delete(ctx context.Context, id uuid.UUID) error {
	if err := r.db.WithContext(ctx).Where("id = ?", id).Delete(&Subscription{}).Error; err != nil {
		return apperror.Internal(err)
	}
	return nil
}

// Recipients are the subscriptions of the point's accounts with one of the
// roles, resolved now so a moved or demoted account stops receiving.
func (r *Repository) Recipients(ctx context.Context, washingPointID uuid.UUID, roles []user.Role) ([]Subscription, error) {
	var subs []Subscription
	err := r.db.WithContext(ctx).
		Joins("JOIN users ON users.id = web_push_subscriptions.user_id").
		Where("users.washing_point_id = ? AND users.role IN ?", washingPointID, roles).
		Find(&subs).Error
	if err != nil {
		return nil, apperror.Internal(err)
	}
	return subs, nil
}
