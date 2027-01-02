package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/storage"
)

type NotificationStore struct {
	b *backend
}

func (s *NotificationStore) CreateNotification(_ context.Context, n storage.Notification) (*storage.Notification, bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	n.RecipientSubjectID = strings.TrimSpace(n.RecipientSubjectID)
	n.Kind = strings.TrimSpace(n.Kind)
	n.Title = strings.TrimSpace(n.Title)
	n.DedupeKey = strings.TrimSpace(n.DedupeKey)
	if n.RecipientSubjectID == "" || n.Kind == "" || n.Title == "" {
		return nil, false, storage.ErrInvalid
	}
	if n.DedupeKey != "" {
		for _, existing := range s.b.notifications {
			if existing.RecipientSubjectID == n.RecipientSubjectID && existing.DedupeKey == n.DedupeKey {
				cp := cloneNotification(existing)
				return &cp, false, nil
			}
		}
	}
	if strings.TrimSpace(n.ID) == "" {
		id, err := objectid.RandomID("ntf")
		if err != nil {
			return nil, false, err
		}
		n.ID = id
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}
	s.b.notifications[n.ID] = cloneNotification(n)
	cp := cloneNotification(n)
	return &cp, true, nil
}

func (s *NotificationStore) ListNotifications(_ context.Context, recipientSubjectID string, unreadOnly bool, limit int) ([]storage.Notification, int, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return nil, 0, storage.ErrInvalid
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var all []storage.Notification
	unreadCount := 0
	for _, n := range s.b.notifications {
		if n.RecipientSubjectID != recipientSubjectID {
			continue
		}
		if n.ReadAt == nil {
			unreadCount++
		}
		if unreadOnly && n.ReadAt != nil {
			continue
		}
		all = append(all, cloneNotification(n))
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].CreatedAt.After(all[j].CreatedAt)
		}
		return all[i].ID > all[j].ID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, unreadCount, nil
}

func (s *NotificationStore) MarkNotificationRead(_ context.Context, recipientSubjectID, id string) (*storage.Notification, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	id = strings.TrimSpace(id)
	if recipientSubjectID == "" || id == "" {
		return nil, storage.ErrInvalid
	}
	n, ok := s.b.notifications[id]
	if !ok || n.RecipientSubjectID != recipientSubjectID {
		return nil, storage.ErrNotFound
	}
	if n.ReadAt == nil {
		now := time.Now().UTC()
		n.ReadAt = &now
		s.b.notifications[id] = n
	}
	cp := cloneNotification(n)
	return &cp, nil
}

func (s *NotificationStore) MarkAllNotificationsRead(_ context.Context, recipientSubjectID string) (int64, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return 0, storage.ErrInvalid
	}
	var updated int64
	now := time.Now().UTC()
	for id, n := range s.b.notifications {
		if n.RecipientSubjectID == recipientSubjectID && n.ReadAt == nil {
			t := now
			n.ReadAt = &t
			s.b.notifications[id] = n
			updated++
		}
	}
	return updated, nil
}

func (s *NotificationStore) GetNotificationPreferences(_ context.Context, subjectID string) (storage.NotificationPreferences, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return storage.NotificationPreferences{}, storage.ErrInvalid
	}
	if prefs, ok := s.b.notificationPrefs[subjectID]; ok {
		return prefs, nil
	}
	return storage.DefaultNotificationPreferences(subjectID), nil
}

func (s *NotificationStore) GetNotificationPreferencesByIDs(_ context.Context, subjectIDs []string) (map[string]storage.NotificationPreferences, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]storage.NotificationPreferences, len(subjectIDs))
	for _, raw := range subjectIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if prefs, ok := s.b.notificationPrefs[id]; ok {
			out[id] = prefs
		} else {
			out[id] = storage.DefaultNotificationPreferences(id)
		}
	}
	return out, nil
}

func (s *NotificationStore) UpsertNotificationPreferences(_ context.Context, prefs storage.NotificationPreferences) (storage.NotificationPreferences, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	prefs.SubjectID = strings.TrimSpace(prefs.SubjectID)
	if prefs.SubjectID == "" {
		return storage.NotificationPreferences{}, storage.ErrInvalid
	}
	norm, err := storage.NormalizeAndValidateNotificationPreferences(prefs)
	if err != nil {
		return storage.NotificationPreferences{}, err
	}
	norm.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)
	if s.b.notificationPrefs == nil {
		s.b.notificationPrefs = make(map[string]storage.NotificationPreferences)
	}
	s.b.notificationPrefs[norm.SubjectID] = norm
	return norm, nil
}

func cloneNotification(n storage.Notification) storage.Notification {
	if n.ReadAt != nil {
		t := *n.ReadAt
		n.ReadAt = &t
	}
	return n
}
