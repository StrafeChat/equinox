package discover

import (
	"context"
	"maps"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/themecss"
)

// Themes on Discover. Anyone may submit a theme they made; like a space or a bot it waits
// for an instance administrator, and only approved themes are in the directory. A theme is
// its colours (the client's design tokens) plus optional CSS, which is checked to load
// nothing (internal/themecss) - a theme restyles Strafe, it never reaches anywhere else.
//
// Changing what a theme looks like (its name, colours or CSS) sends it back to the queue,
// even when it was approved: what the administrator approved is what people install.
// Editing only the description or tags keeps an approved theme listed.

const (
	// MaxThemesPerAuthor bounds one person's submissions, pending and approved together.
	MaxThemesPerAuthor = 25
	MaxThemeName       = 60
	maxThemeColors     = 48
)

var (
	colorKeyRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9]{0,31}$`)
	hex6Re     = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	hex3Re     = regexp.MustCompile(`^#[0-9a-f]{3}$`)
)

// cleanTheme checks a submission. Colour keys are not tied to a fixed list - newer clients
// add tokens - but each must be a plain identifier with a #rrggbb value.
func cleanTheme(in ThemeInput) (*Theme, string, []string, error) {
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n == 0 || n > MaxThemeName || strings.ContainsAny(name, "\n\r") {
		return nil, "", nil, ErrInvalidTheme
	}
	if in.Appearance != "dark" && in.Appearance != "light" {
		return nil, "", nil, ErrInvalidTheme
	}
	if len(in.Colors) == 0 || len(in.Colors) > maxThemeColors {
		return nil, "", nil, ErrInvalidTheme
	}
	colors := make(map[string]string, len(in.Colors))
	for k, v := range in.Colors {
		v = strings.ToLower(strings.TrimSpace(v))
		if hex3Re.MatchString(v) {
			v = "#" + string([]byte{v[1], v[1], v[2], v[2], v[3], v[3]})
		}
		if !colorKeyRe.MatchString(k) || !hex6Re.MatchString(v) {
			return nil, "", nil, ErrInvalidTheme
		}
		colors[k] = v
	}
	if err := themecss.Check(in.CSS); err != nil {
		return nil, "", nil, err
	}
	desc, tags, err := cleanInput(ApplyInput{Tagline: in.Description, Tags: in.Tags})
	if err != nil {
		return nil, "", nil, err
	}
	return &Theme{Name: name, Appearance: in.Appearance, Colors: colors, CSS: strings.TrimSpace(in.CSS)}, desc, tags, nil
}

func sameLook(a, b *Theme) bool {
	return a.Name == b.Name && a.Appearance == b.Appearance && a.CSS == b.CSS && maps.Equal(a.Colors, b.Colors)
}

func themeCard(t *Theme, withCSS bool) *ThemeCard {
	colors := t.Colors
	if colors == nil {
		colors = map[string]string{}
	}
	card := &ThemeCard{ID: id.Format(t.ID), Name: t.Name, Appearance: t.Appearance, Colors: colors, HasCSS: t.CSS != "", UpdatedAt: t.UpdatedAt}
	if withCSS {
		css := t.CSS
		card.CSS = &css
	}
	return card
}

// themeEntry is a theme listing with its card. withCSS fills the CSS; the author is named
// on every card - publishing a theme is publishing it under your name.
func (s *Service) themeEntry(ctx context.Context, l *Listing, withCSS bool) (Entry, bool) {
	e := Entry{Listing: *l}
	if e.Tags == nil {
		e.Tags = []string{}
	}
	t, err := s.repo.GetTheme(ctx, l.ID)
	if err != nil {
		return e, false
	}
	if t == nil {
		_ = s.repo.Delete(ctx, KindTheme, l.ID)
		return e, false
	}
	e.Theme = themeCard(t, withCSS)
	if u, _ := s.users.GetByID(ctx, t.AuthorID); u != nil {
		e.Theme.Author = userRef(u)
	}
	return e, true
}

func (s *Service) myThemeListings(ctx context.Context, actorID int64) ([]Listing, error) {
	list, err := s.repo.List(ctx, KindTheme)
	if err != nil {
		return nil, err
	}
	out := []Listing{}
	for _, l := range list {
		if l.RequestedBy == actorID {
			out = append(out, l)
		}
	}
	return out, nil
}

// SubmitTheme files a new theme for review.
func (s *Service) SubmitTheme(ctx context.Context, actorID int64, in ThemeInput) (*Entry, error) {
	t, desc, tags, err := cleanTheme(in)
	if err != nil {
		return nil, err
	}
	mine, err := s.myThemeListings(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if len(mine) >= MaxThemesPerAuthor {
		return nil, ErrTooManyThemes
	}
	now := time.Now().UTC()
	t.ID, t.AuthorID, t.CreatedAt, t.UpdatedAt = id.Next(), actorID, now, now
	if err := s.repo.PutTheme(ctx, t); err != nil {
		return nil, err
	}
	l := &Listing{Kind: KindTheme, ID: t.ID, Status: StatusPending, Tagline: desc, Tags: tags, RequestedBy: actorID, RequestedAt: now}
	if err := s.repo.Put(ctx, l); err != nil {
		return nil, err
	}
	e := Entry{Listing: *l, Theme: themeCard(t, true)}
	return &e, nil
}

// UpdateTheme changes the author's own theme (see the package comment on re-review).
func (s *Service) UpdateTheme(ctx context.Context, actorID, themeID int64, in ThemeInput) (*Entry, error) {
	cur, err := s.repo.GetTheme(ctx, themeID)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, ErrNotFound
	}
	if cur.AuthorID != actorID {
		return nil, ErrNotThemeAuthor
	}
	next, desc, tags, err := cleanTheme(in)
	if err != nil {
		return nil, err
	}
	l, err := s.repo.Get(ctx, KindTheme, themeID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	keep := l != nil && l.Status == StatusApproved && sameLook(cur, next)
	next.ID, next.AuthorID, next.CreatedAt, next.UpdatedAt = cur.ID, cur.AuthorID, cur.CreatedAt, now
	if sameLook(cur, next) {
		next.UpdatedAt = cur.UpdatedAt
	}
	if err := s.repo.PutTheme(ctx, next); err != nil {
		return nil, err
	}
	out := &Listing{Kind: KindTheme, ID: themeID, Status: StatusPending, Tagline: desc, Tags: tags, RequestedBy: actorID, RequestedAt: now}
	if keep {
		out.Status, out.RequestedAt, out.ReviewedBy, out.ReviewedAt = StatusApproved, l.RequestedAt, l.ReviewedBy, l.ReviewedAt
	}
	if err := s.repo.Put(ctx, out); err != nil {
		return nil, err
	}
	s.invalidate(ctx)
	e := Entry{Listing: *out, Theme: themeCard(next, true)}
	return &e, nil
}

// DeleteTheme removes a theme from Discover: its author may, and so may an instance
// administrator (logged, like any removal).
func (s *Service) DeleteTheme(ctx context.Context, actorID, themeID int64) error {
	t, err := s.repo.GetTheme(ctx, themeID)
	if err != nil {
		return err
	}
	if t == nil {
		return ErrNotFound
	}
	if t.AuthorID != actorID {
		if err := s.requireAdmin(ctx, actorID); err != nil {
			if err == ErrNotAdmin {
				return ErrNotThemeAuthor
			}
			return err
		}
		s.admin.RecordAudit(ctx, actorID, AuditRemove, targetTheme, themeID, "")
	}
	if err := s.repo.Delete(ctx, KindTheme, themeID); err != nil {
		return err
	}
	if err := s.repo.DeleteTheme(ctx, themeID); err != nil {
		return err
	}
	s.invalidate(ctx)
	return nil
}

// Theme is one theme with its CSS, to install or edit: an approved one for anybody, any
// other only for its author or an administrator.
func (s *Service) Theme(ctx context.Context, actorID, themeID int64) (*Entry, error) {
	l, err := s.repo.Get(ctx, KindTheme, themeID)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, ErrNotFound
	}
	owner := l.RequestedBy == actorID
	if l.Status != StatusApproved && !owner {
		if ok, err := s.admin.IsAdmin(ctx, actorID); err != nil {
			return nil, err
		} else if !ok {
			return nil, ErrNotFound
		}
	}
	e, ok := s.themeEntry(ctx, l, true)
	if !ok {
		return nil, ErrNotFound
	}
	if !owner {
		e.RequestedBy, e.ReviewedBy, e.Note = 0, 0, ""
	}
	return &e, nil
}

// MyThemes is everything the actor has submitted, whatever became of it, newest first.
func (s *Service) MyThemes(ctx context.Context, actorID int64) ([]Entry, error) {
	mine, err := s.myThemeListings(ctx, actorID)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for i := range mine {
		if e, ok := s.themeEntry(ctx, &mine[i], true); ok {
			out = append(out, e)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// PurgeAuthor deletes every theme an account submitted (account deletion).
func (s *Service) PurgeAuthor(ctx context.Context, userID int64) (int, error) {
	mine, err := s.myThemeListings(ctx, userID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, l := range mine {
		if err := s.repo.Delete(ctx, KindTheme, l.ID); err != nil {
			return n, err
		}
		if err := s.repo.DeleteTheme(ctx, l.ID); err != nil {
			return n, err
		}
		n++
	}
	if n > 0 {
		s.invalidate(ctx)
	}
	return n, nil
}
