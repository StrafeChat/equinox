package spaces

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

var (
	ErrEmojiNotFound    = errors.New("emoji not found")
	ErrInvalidEmojiName = errors.New("emoji names are 2-32 letters, numbers, or underscores")
	ErrEmojiNameTaken   = errors.New("an emoji with that name already exists in this space")
	ErrEmojiLimit       = errors.New("this space has reached its custom emoji limit")
)

var emojiNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{2,32}$`)

// CanManageEmojis: Manage Emojis, Manage Space, or Administrator (owner implicitly).
func (s *Service) CanManageEmojis(ctx context.Context, actorID, spaceID int64) error {
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if permissions.Has(base, permissions.PermManageEmojis) ||
		permissions.Has(base, permissions.PermManageSpace) ||
		permissions.Has(base, permissions.PermAdministrator) {
		return nil
	}
	return ErrMissingPerm
}

// ListEmojis returns a space's custom emoji. Members only.
func (s *Service) ListEmojis(ctx context.Context, userID, spaceID int64) ([]SpaceEmoji, error) {
	ok, err := s.repo.IsMember(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotMember
	}
	return s.repo.ListEmojis(ctx, spaceID)
}

// ListEmojisForUser returns the custom emoji of every space the user is in - what the
// picker offers, since a member may use any of them anywhere in the app.
func (s *Service) ListEmojisForUser(ctx context.Context, userID int64) ([]SpaceEmoji, error) {
	rows, err := s.ListSpacesForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	var out []SpaceEmoji
	for _, row := range rows {
		list, err := s.repo.ListEmojis(ctx, row.SpaceID)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	return out, nil
}

// LookupEmoji resolves an emoji id seen in a message, for viewers who aren't members of
// its home space. Nothing here is secret - the image URL is already in every message
// that uses it.
func (s *Service) LookupEmoji(ctx context.Context, emojiID int64) (*SpaceEmojiRef, error) {
	ref, err := s.repo.GetEmojiByID(ctx, emojiID)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return nil, ErrEmojiNotFound
	}
	return ref, nil
}

// RecordForeignEmoji remembers an emoji another instance described - a message or a
// reaction that reached us used it - so LookupEmoji can render it here. It only ever
// fills a gap: an id this instance already knows (one of its own spaces' emoji, or a
// mirrored space's) is left untouched, so a peer can add to what we can show but never
// change what we have. Stored under space 0, "no space of ours".
func (s *Service) RecordForeignEmoji(ctx context.Context, ref *SpaceEmojiRef) error {
	if ref == nil || ref.ID == 0 || ref.URL == "" {
		return nil
	}
	ref.SpaceID = 0
	return s.repo.InsertEmojiRefIfAbsent(ctx, ref)
}

// ValidateEmojiName normalises and checks a proposed name.
func ValidateEmojiName(name string) (string, error) {
	name = strings.TrimSpace(strings.Trim(strings.TrimSpace(name), ":"))
	if !emojiNameRe.MatchString(name) {
		return "", ErrInvalidEmojiName
	}
	return name, nil
}

func emojiNameTaken(list []SpaceEmoji, name string, exceptID int64) bool {
	for _, e := range list {
		if e.ID != exceptID && strings.EqualFold(e.Name, name) {
			return true
		}
	}
	return false
}

func findEmoji(list []SpaceEmoji, emojiID int64) *SpaceEmoji {
	for i := range list {
		if list[i].ID == emojiID {
			return &list[i]
		}
	}
	return nil
}

// EmojiRefByID looks an emoji up by its global id (nil when none has it).
func (s *Service) EmojiRefByID(ctx context.Context, emojiID int64) (*SpaceEmojiRef, error) {
	return s.repo.GetEmojiByID(ctx, emojiID)
}

// CreateEmoji records an image already uploaded to Nebula. Mirror imports
// use the repository directly because the origin already admitted the emoji.
func (s *Service) CreateEmoji(ctx context.Context, actorID, spaceID, emojiID int64, name, url string, animated bool) (*SpaceEmoji, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteCreateEmoji(ctx, origin, spaceID, actor, emojiID, name, url, animated)
	}
	if err := s.CanManageEmojis(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	name, err := ValidateEmojiName(name)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	e := &SpaceEmoji{
		SpaceID:   spaceID,
		ID:        emojiID,
		Name:      name,
		URL:       url,
		Animated:  animated,
		CreatorID: actorID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	err = s.repo.WithEmojiWrite(ctx, spaceID, func(ctx context.Context, list []SpaceEmoji) error {
		if len(list) >= MaxEmojisPerSpace {
			return ErrEmojiLimit
		}
		if emojiNameTaken(list, name, 0) {
			return ErrEmojiNameTaken
		}
		return s.repo.CreateEmoji(ctx, e)
	})
	if err != nil {
		return nil, err
	}
	s.publishSpaceEvent(ctx, spaceID, "SPACE_EMOJI_CREATE", spaceEmojiEventData(e))
	s.fedEmojiChanged(ctx, spaceID, e, false)
	s.audit(ctx, spaceID, actorID, AuditEmojiCreate, id.Format(e.ID), map[string]change{"name": {New: e.Name}}, "")
	return e, nil
}

func (s *Service) RenameEmoji(ctx context.Context, actorID, spaceID, emojiID int64, name string) (*SpaceEmoji, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteRenameEmoji(ctx, origin, spaceID, actor, emojiID, name)
	}
	if err := s.CanManageEmojis(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	name, err := ValidateEmojiName(name)
	if err != nil {
		return nil, err
	}
	var e *SpaceEmoji
	now := time.Now().UTC()
	err = s.repo.WithEmojiWrite(ctx, spaceID, func(ctx context.Context, list []SpaceEmoji) error {
		e = findEmoji(list, emojiID)
		if e == nil {
			return ErrEmojiNotFound
		}
		if emojiNameTaken(list, name, emojiID) {
			return ErrEmojiNameTaken
		}
		return s.repo.UpdateEmojiName(ctx, spaceID, emojiID, name, now)
	})
	if err != nil {
		return nil, err
	}
	oldName := e.Name
	e.Name = name
	e.UpdatedAt = now
	s.publishSpaceEvent(ctx, spaceID, "SPACE_EMOJI_UPDATE", spaceEmojiEventData(e))
	s.fedEmojiChanged(ctx, spaceID, e, false)
	s.audit(ctx, spaceID, actorID, AuditEmojiUpdate, id.Format(e.ID), map[string]change{"name": {Old: oldName, New: name}}, "")
	return e, nil
}

// DeleteEmoji removes the record and returns it so the handler can delete the image.
func (s *Service) DeleteEmoji(ctx context.Context, actorID, spaceID, emojiID int64) (*SpaceEmoji, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteDeleteEmoji(ctx, origin, spaceID, actor, emojiID)
	}
	if err := s.CanManageEmojis(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	// A rename must not upsert an emoji that a concurrent delete removed.
	var e *SpaceEmoji
	err := s.repo.WithEmojiWrite(ctx, spaceID, func(ctx context.Context, list []SpaceEmoji) error {
		e = findEmoji(list, emojiID)
		if e == nil {
			return ErrEmojiNotFound
		}
		return s.repo.DeleteEmoji(ctx, spaceID, emojiID)
	})
	if err != nil {
		return nil, err
	}
	s.publishSpaceEvent(ctx, spaceID, "SPACE_EMOJI_DELETE", map[string]interface{}{
		"emoji_id": id.Format(emojiID),
	})
	s.fedEmojiChanged(ctx, spaceID, e, true)
	s.audit(ctx, spaceID, actorID, AuditEmojiDelete, id.Format(emojiID), map[string]change{"name": {Old: e.Name}}, "")
	return e, nil
}

func spaceEmojiEventData(e *SpaceEmoji) map[string]interface{} {
	return map[string]interface{}{
		"id":         id.Format(e.ID),
		"space_id":   id.Format(e.SpaceID),
		"name":       e.Name,
		"url":        e.URL,
		"animated":   e.Animated,
		"creator_id": id.Format(e.CreatorID),
		"created_at": e.CreatedAt,
		"updated_at": e.UpdatedAt,
	}
}
