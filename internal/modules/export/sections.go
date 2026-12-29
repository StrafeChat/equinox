package export

import (
	"context"
	"io"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/connections"
	"github.com/StrafeChat/equinox/internal/modules/discover"
	"github.com/StrafeChat/equinox/internal/modules/games"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/oauth"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/saved"
	"github.com/StrafeChat/equinox/internal/modules/scheduled"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/sso"
)

// Sources is what an archive is read from: each module's own reads.
type Sources struct {
	Users interface {
		GetByID(ctx context.Context, id int64) (*auth.User, error)
		GetByIDs(ctx context.Context, ids []int64) ([]*auth.User, error)
	}
	Sessions interface {
		ListByUser(ctx context.Context, userID int64) ([]auth.Session, error)
		GetByUserSession(ctx context.Context, userID, sessionID int64) (*auth.Session, error)
	}
	Passkeys interface {
		ListWebAuthnCredentials(ctx context.Context, userID int64) ([]auth.WebAuthnCredentialRow, error)
	}
	Relationships interface {
		GetIncoming(ctx context.Context, toUserID int64) ([]relationships.Request, error)
		GetOutgoing(ctx context.Context, fromUserID int64) ([]relationships.Request, error)
		GetNicknames(ctx context.Context, userID int64, targetIDs []int64) (map[int64]string, error)
	}
	Rooms interface {
		ListByUser(ctx context.Context, userID int64) ([]rooms.RoomRow, error)
		ListUserThreadIDs(ctx context.Context, userID int64) ([]int64, error)
		ListBySpace(ctx context.Context, spaceID int64) ([]rooms.RoomBySpaceRow, error)
		GetByIDs(ctx context.Context, ids []int64) ([]*rooms.Room, error)
		GetParticipants(ctx context.Context, roomID int64) ([]int64, error)
	}
	Spaces interface {
		AccountSpaceIDs(ctx context.Context, userID int64, known []int64) ([]int64, error)
		AccountEvents(ctx context.Context, userID int64, spaceIDs []int64) ([]spaces.SpaceEvent, error)
		VisibleSpaceRooms(ctx context.Context, userID, spaceID int64) ([]*rooms.Room, *spaces.Snapshot, error)
		SpaceRoles(ctx context.Context, spaceID int64) ([]spaces.SpaceRole, error)
	}
	SpaceRows interface {
		GetByID(ctx context.Context, id int64) (*spaces.Space, error)
		GetMember(ctx context.Context, spaceID, userID int64) (*spaces.SpaceMember, error)
	}
	Messages interface {
		Each(ctx context.Context, roomID, senderID, beforeID int64, fn func(*messages.Message) bool) error
		Versions(ctx context.Context, roomID, senderID int64) (map[int64][]messages.Version, error)
	}
	Connections interface {
		List(ctx context.Context, userID int64) ([]connections.Connection, error)
		PublicPage(ctx context.Context, userID int64) (bool, error)
	}
	Applications interface {
		ListByOwner(ctx context.Context, ownerID int64) ([]applications.Application, error)
	}
	Grants interface {
		ListGrants(ctx context.Context, userID int64) ([]oauth.Grant, error)
	}
	ApplicationRows interface {
		GetByID(ctx context.Context, id int64) (*applications.Application, error)
	}
	Push interface {
		ListByUser(ctx context.Context, userID int64) ([]push.Subscription, error)
	}
	SSO interface {
		ListByUser(ctx context.Context, userID int64) ([]sso.Identity, error)
	}
	Themes interface {
		List(ctx context.Context, kind string) ([]discover.Listing, error)
		GetTheme(ctx context.Context, id int64) (*discover.Theme, error)
	}
	Saved interface {
		List(ctx context.Context, userID int64) ([]saved.Item, error)
	}
	Scheduled interface {
		List(ctx context.Context, userID int64) ([]scheduled.Item, error)
	}
	Games interface {
		Enabled(ctx context.Context, userID int64) (bool, error)
		List(ctx context.Context, userID int64) ([]games.Played, error)
	}
	// SpaceLayout is the person's order and folders of spaces, nil when they have none.
	SpaceLayout func(ctx context.Context, userID int64) (any, error)
	// Holds is whether an address is an upload in this instance's own store. One in a space
	// hosted elsewhere is not, and stays an address in the archive.
	Holds func(url string) bool
	// Open reads an upload this instance holds.
	Open func(ctx context.Context, url string) (io.ReadCloser, error)
}

// section is one JSON file of the archive. Its rows are built field by field, never by
// marshalling a database row: a column added later must not put a secret in people's exports.
type section struct {
	path, title, about string
	read               func(ctx context.Context, u *auth.User, places []*Place) (data any, items int, err error)
}

func (s *Service) sections() []section {
	return []section{
		{"account.json", "Account and settings", "Your profile, your email address and the settings kept with your account. Settings a device keeps to itself, such as its theme and keybinds, are not known to the server.", s.account},
		{"relationships.json", "People", "Your friends, friend requests, the people you blocked or ignore, and the nicknames you gave.", s.relationships},
		{"spaces.json", "Spaces", "The spaces you are in, with your roles and your profile there, and how you arranged them.", s.spaces},
		{"rooms.json", "Rooms", "Your PMs and group PMs, with who is in them, and the rooms you muted or changed notifications for.", s.rooms},
		{"saved_messages.json", "Saved messages", "The messages you saved and your reminders. Only which message it is: its text belongs to whoever wrote it.", s.saved},
		{"scheduled_messages.json", "Scheduled messages", "Messages you have written that were not sent yet.", s.scheduled},
		{"events.json", "Events", "The events in your spaces that you answered or created, with the reminder you asked for. An event is deleted two weeks after it ends.", s.events},
		{"connections.json", "Connections", "Your linked accounts elsewhere, and who can see each.", s.connections},
		{"applications.json", "Applications you own", "Your bots and OAuth2 applications, without their secrets and tokens.", s.applications},
		{"authorized_applications.json", "Applications you authorized", "The applications you let use your account, and what for.", s.authorized},
		{"themes.json", "Published themes", "The themes you published on Discover, whole.", s.themes},
		{"activity.json", "Recent activity", "The games you played lately, if you turned that history on.", s.activity},
		{"security.json", "Sessions and sign-in", "Where your account is signed in, your passkeys by name, and the devices that receive notifications.", s.security},
	}
}

// when leaves an unset time out of the JSON.
func when(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// list is s, empty rather than null in the JSON.
func list[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

type object = map[string]any

func (s *Service) account(_ context.Context, u *auth.User, _ []*Place) (any, int, error) {
	return object{
		"id": id.Format(u.ID), "username": u.Username, "display_name": u.DisplayName,
		"email": u.Email, "email_verified": u.VerifiedEmail,
		"date_of_birth": when(u.DateOfBirth), "pronouns": u.Pronouns, "about_me": u.AboutMe, "bio": u.Bio,
		"accent_color": u.AccentColor, "avatar": u.Avatar, "banner": u.Banner,
		"status": u.Presence.Status, "custom_status": u.Presence.CustomStatus,
		"badges": auth.PublicFlags(u), "created_at": when(u.CreatedAt), "updated_at": when(u.UpdatedAt),
		"settings": object{
			"locale": u.Locale, "show_birthday": u.BirthdayOptIn, "allow_pms_from_bots": !u.BlockBotPMs,
			"two_factor_app": u.TOTPEnabled,
		},
	}, 1, nil
}

func (s *Service) relationships(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	in, err := s.src.Relationships.GetIncoming(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	out, err := s.src.Relationships.GetOutgoing(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	nick, err := s.src.Relationships.GetNicknames(ctx, u.ID, u.Relationships)
	if err != nil {
		return nil, 0, err
	}
	friends, err := s.people(ctx, u.Relationships)
	if err != nil {
		return nil, 0, err
	}
	for i, uid := range u.Relationships {
		friends[i].Nickname = nick[uid]
	}
	blocked, err := s.people(ctx, u.Blocks)
	if err != nil {
		return nil, 0, err
	}
	ignored, err := s.people(ctx, u.Ignores)
	if err != nil {
		return nil, 0, err
	}
	requests := func(reqs []relationships.Request, other func(relationships.Request) int64) ([]object, error) {
		ids := make([]int64, len(reqs))
		for i, r := range reqs {
			ids[i] = other(r)
		}
		who, err := s.people(ctx, ids)
		rows := make([]object, len(who))
		for i := range who {
			rows[i] = object{"user": who[i], "created_at": when(reqs[i].CreatedAt)}
		}
		return rows, err
	}
	incoming, err := requests(in, func(r relationships.Request) int64 { return r.FromUserID })
	if err != nil {
		return nil, 0, err
	}
	outgoing, err := requests(out, func(r relationships.Request) int64 { return r.ToUserID })
	if err != nil {
		return nil, 0, err
	}
	return object{"friends": friends, "incoming_requests": incoming, "outgoing_requests": outgoing, "blocked": blocked, "ignored": ignored},
		len(friends) + len(incoming) + len(outgoing) + len(blocked) + len(ignored), nil
}

func (s *Service) spaces(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	ids, err := s.src.Spaces.AccountSpaceIDs(ctx, u.ID, u.Spaces)
	if err != nil {
		return nil, 0, err
	}
	rows := []object{}
	for _, sid := range ids {
		sp, err := s.src.SpaceRows.GetByID(ctx, sid)
		if err != nil {
			return nil, 0, err
		}
		m, err := s.src.SpaceRows.GetMember(ctx, sid, u.ID)
		if err != nil {
			return nil, 0, err
		}
		if sp == nil || m == nil {
			continue
		}
		roles, err := s.src.Spaces.SpaceRoles(ctx, sid)
		if err != nil {
			return nil, 0, err
		}
		holds := map[int64]bool{}
		for _, r := range m.RoleIDs {
			holds[r] = true
		}
		mine := []object{}
		for _, r := range roles {
			if holds[r.ID] {
				mine = append(mine, object{"id": id.Format(r.ID), "name": r.Name})
			}
		}
		rows = append(rows, object{
			"id": id.Format(sid), "name": sp.Name, "owner": sp.OwnerID == u.ID, "joined_at": when(m.JoinedAt), "roles": mine,
			"profile": object{"nickname": m.Nickname, "avatar": m.Avatar, "banner": m.Banner, "about_me": m.AboutMe, "bio": m.Bio, "pronouns": m.Pronouns},
		})
	}
	layout, err := s.src.SpaceLayout(ctx, u.ID)
	return object{"spaces": rows, "arrangement": layout}, len(rows), err
}

func (s *Service) rooms(_ context.Context, _ *auth.User, places []*Place) (any, int, error) {
	rows := []*Place{}
	for _, p := range places {
		if p.space == 0 || p.Muted || p.Notify != 0 {
			rows = append(rows, p)
		}
	}
	return object{"rooms": rows}, len(rows), nil
}

func (s *Service) saved(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	items, err := s.src.Saved.List(ctx, u.ID)
	rows := make([]object, 0, len(items))
	for _, it := range items {
		rows = append(rows, object{"message_id": id.Format(it.MessageID), "room_id": id.Format(it.RoomID),
			"saved_at": when(it.SavedAt), "remind_at": it.RemindAt, "reminded_at": it.RemindedAt})
	}
	return object{"saved_messages": rows}, len(rows), err
}

func (s *Service) events(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	ids, err := s.src.Spaces.AccountSpaceIDs(ctx, u.ID, u.Spaces)
	if err != nil {
		return nil, 0, err
	}
	events, err := s.src.Spaces.AccountEvents(ctx, u.ID, ids)
	rows := make([]object, 0, len(events))
	for _, e := range events {
		row := object{"id": id.Format(e.ID), "space_id": id.Format(e.SpaceID), "title": e.Title, "start_at": when(e.StartAt), "end_at": when(e.EndAt),
			"timezone": e.Timezone, "recurrence": e.Recurrence, "created_by_you": e.CreatorID == u.ID}
		if e.CreatorID == u.ID {
			row["description"] = e.Description
		}
		if e.Mine != nil {
			row["answer"], row["remind_minutes_before"], row["answered_at"] = e.Mine.Status, e.Mine.Remind, when(e.Mine.AnsweredAt)
		}
		rows = append(rows, row)
	}
	return object{"events": rows}, len(rows), err
}

func (s *Service) scheduled(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	items, err := s.src.Scheduled.List(ctx, u.ID)
	rows := make([]object, 0, len(items))
	for _, it := range items {
		row := object{"id": id.Format(it.ID), "room_id": id.Format(it.RoomID), "send_at": when(it.SendAt), "created_at": when(it.CreatedAt),
			"status": it.State, "encrypted": it.Encrypted}
		if !it.Encrypted {
			row["text"], row["attachments"] = it.Content, list(it.Attachments)
		}
		rows = append(rows, row)
	}
	return object{"scheduled_messages": rows}, len(rows), err
}

func (s *Service) connections(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	items, err := s.src.Connections.List(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	public, err := s.src.Connections.PublicPage(ctx, u.ID)
	rows := make([]object, 0, len(items))
	for _, c := range items {
		rows = append(rows, object{"provider": c.Provider, "id": c.ExternalID, "name": c.Name, "url": c.URL, "visibility": c.Visibility,
			"status": c.Status, "verified_at": when(c.VerifiedAt), "created_at": when(c.CreatedAt)})
	}
	return object{"connections": rows, "public_page": public}, len(rows), err
}

func (s *Service) applications(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	apps, err := s.src.Applications.ListByOwner(ctx, u.ID)
	rows := make([]object, 0, len(apps))
	for _, a := range apps {
		row := object{"id": id.Format(a.ID), "name": a.Name, "description": a.Description, "icon": a.Icon, "redirect_uris": list(a.RedirectURIs),
			"created_at": when(a.CreatedAt), "updated_at": when(a.UpdatedAt)}
		if a.HasBot() {
			row["bot"] = object{"user_id": id.Format(a.BotUserID), "public": a.BotPublic}
		}
		rows = append(rows, row)
	}
	return object{"applications": rows}, len(rows), err
}

func (s *Service) authorized(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	grants, err := s.src.Grants.ListGrants(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	rows := make([]object, 0, len(grants))
	for _, g := range grants {
		row := object{"application_id": id.Format(g.ApplicationID), "scopes": list(g.Scopes), "created_at": when(g.CreatedAt)}
		a, err := s.src.ApplicationRows.GetByID(ctx, g.ApplicationID)
		if err != nil {
			return nil, 0, err
		}
		if a != nil {
			row["name"] = a.Name
		}
		rows = append(rows, row)
	}
	return object{"authorized_applications": rows}, len(rows), nil
}

func (s *Service) themes(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	all, err := s.src.Themes.List(ctx, discover.KindTheme)
	if err != nil {
		return nil, 0, err
	}
	rows := []object{}
	for _, l := range all {
		if l.RequestedBy != u.ID {
			continue
		}
		t, err := s.src.Themes.GetTheme(ctx, l.ID)
		if err != nil {
			return nil, 0, err
		}
		if t == nil || t.AuthorID != u.ID {
			continue
		}
		rows = append(rows, object{"id": id.Format(t.ID), "name": t.Name, "appearance": t.Appearance, "colors": t.Colors, "css": t.CSS,
			"tagline": l.Tagline, "tags": list(l.Tags), "status": l.Status, "created_at": when(t.CreatedAt), "updated_at": when(t.UpdatedAt)})
	}
	return object{"themes": rows}, len(rows), nil
}

func (s *Service) activity(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	on, err := s.src.Games.Enabled(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	played, err := s.src.Games.List(ctx, u.ID)
	rows := make([]object, 0, len(played))
	for _, p := range played {
		rows = append(rows, object{"name": p.Name, "started_at": when(time.UnixMilli(p.StartedAt)), "last_played_at": when(time.UnixMilli(p.LastPlayedAt))})
	}
	return object{"history_enabled": on, "games": rows}, len(rows), err
}

func (s *Service) security(ctx context.Context, u *auth.User, _ []*Place) (any, int, error) {
	sessions, err := s.src.Sessions.ListByUser(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	live := []object{}
	for _, x := range sessions {
		if !x.RevokedAt.IsZero() || !x.ExpiresAt.After(s.now()) {
			continue
		}
		live = append(live, object{"id": id.Format(x.SessionID), "created_at": when(x.CreatedAt), "expires_at": when(x.ExpiresAt),
			"ip_address": x.IPAddress, "user_agent": x.UserAgent, "device_name": x.DeviceName})
	}
	creds, err := s.src.Passkeys.ListWebAuthnCredentials(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	passkeys := []object{}
	for _, c := range creds {
		passkeys = append(passkeys, object{"name": c.Name, "created_at": when(c.CreatedAt), "last_used_at": when(c.LastUsedAt)})
	}
	subs, err := s.src.Push.ListByUser(ctx, u.ID)
	if err != nil {
		return nil, 0, err
	}
	devices := []object{}
	for _, p := range subs {
		prefs := p.Prefs()
		devices = append(devices, object{"session_id": id.Format(p.SessionID), "kind": p.Kind, "created_at": when(p.CreatedAt),
			"settings": object{"preview": prefs.Preview, "pms": prefs.PM, "spaces": prefs.Space, "calls": prefs.Calls}})
	}
	identities := []object{}
	if s.src.SSO != nil {
		ids, err := s.src.SSO.ListByUser(ctx, u.ID)
		if err != nil {
			return nil, 0, err
		}
		for _, i := range ids {
			identities = append(identities, object{"issuer": i.Issuer, "subject": i.Subject, "linked_at": when(i.LinkedAt)})
		}
	}
	return object{"sessions": live, "passkeys": passkeys, "notification_devices": devices, "single_sign_on": identities}, len(live), nil
}
