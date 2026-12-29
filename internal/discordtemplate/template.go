// Package discordtemplate reads Discord server templates (discord.new/CODE links) so a space
// can be created with the same sections, rooms, roles and permissions.
//
// A template is public: Discord serves it at GET /api/v10/guilds/templates/{code} without
// authentication, and it holds nothing about anyone's server but its layout - no members, no
// messages, no emoji. The instance fetches it, not the browser, so the person creating a space
// never talks to Discord themselves and Discord sees only the instance asking for a code. An
// operator who wants no contact with Discord at all turns it off with DISCORD_TEMPLATES=false.
package discordtemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Discord channel types a template can hold.
const (
	ChannelText         = 0
	ChannelVoice        = 2
	ChannelCategory     = 4
	ChannelAnnouncement = 5
	ChannelStage        = 13
	ChannelDirectory    = 14
	ChannelForum        = 15
	ChannelMedia        = 16
)

// OverwriteRole is a permission overwrite for a role (1 is a member; templates carry none).
const OverwriteRole = 0

var (
	// ErrInvalidCode: the input is not a template code or link.
	ErrInvalidCode = errors.New("that is not a Discord template link or code")
	// ErrNotFound: Discord has no template with that code (deleted, or mistyped).
	ErrNotFound = errors.New("Discord has no template with that code")
	// ErrUnavailable: Discord could not be reached, or answered with something unusable.
	ErrUnavailable = errors.New("could not get the template from Discord right now")
)

// Template is what Discord returns for a code, trimmed to what a space uses.
type Template struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description"`
	UsageCount  int    `json:"usage_count"`
	Guild       Guild  `json:"serialized_source_guild"`
}

// Guild is the template's snapshot of its server. Ids inside it are small placeholder
// integers, not snowflakes: role 0 is @everyone.
type Guild struct {
	Name                        string    `json:"name"`
	Description                 string    `json:"description"`
	VerificationLevel           int       `json:"verification_level"`
	DefaultMessageNotifications int       `json:"default_message_notifications"`
	AFKChannelID                *flexInt  `json:"afk_channel_id"`
	AFKTimeout                  int       `json:"afk_timeout"`
	SystemChannelID             *flexInt  `json:"system_channel_id"`
	SystemChannelFlags          int       `json:"system_channel_flags"`
	Roles                       []Role    `json:"roles"`
	Channels                    []Channel `json:"channels"`
}

// Role is one role, listed from @everyone upwards.
type Role struct {
	ID          flexInt `json:"id"`
	Name        string  `json:"name"`
	Permissions flexU64 `json:"permissions"`
	Color       int     `json:"color"`
	Hoist       bool    `json:"hoist"`
	Mentionable bool    `json:"mentionable"`
}

// Channel is one channel or category.
type Channel struct {
	ID                   flexInt        `json:"id"`
	Type                 int            `json:"type"`
	Name                 string         `json:"name"`
	Position             int            `json:"position"`
	Topic                string         `json:"topic"`
	NSFW                 bool           `json:"nsfw"`
	Bitrate              int            `json:"bitrate"`
	UserLimit            int            `json:"user_limit"`
	RateLimitPerUser     int            `json:"rate_limit_per_user"`
	ParentID             *flexInt       `json:"parent_id"`
	PermissionOverwrites []Overwrite    `json:"permission_overwrites"`
	AvailableTags        []Tag          `json:"available_tags"`
	DefaultReactionEmoji *ReactionEmoji `json:"default_reaction_emoji"`
	DefaultSortOrder     *int           `json:"default_sort_order"`
	DefaultForumLayout   *int           `json:"default_forum_layout"`
	Flags                int            `json:"flags"`
}

// Overwrite is a channel's allow/deny for a role (Type OverwriteRole) or member.
type Overwrite struct {
	ID    flexInt `json:"id"`
	Type  int     `json:"type"`
	Allow flexU64 `json:"allow"`
	Deny  flexU64 `json:"deny"`
}

// Tag is a forum tag. EmojiID names a custom emoji of the source server, which does not come
// with the template.
type Tag struct {
	Name      string  `json:"name"`
	Moderated bool    `json:"moderated"`
	EmojiID   *string `json:"emoji_id"`
	EmojiName *string `json:"emoji_name"`
}

// ReactionEmoji is a forum's default reaction.
type ReactionEmoji struct {
	EmojiID   *string `json:"emoji_id"`
	EmojiName *string `json:"emoji_name"`
}

// flexInt reads a JSON number or a numeric string (Discord has sent both for placeholder ids).
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexInt(v)
	return nil
}

// Int is the id as an int64.
func (f flexInt) Int() int64 { return int64(f) }

// flexU64 reads a permission bitfield, which Discord sends as a decimal string.
type flexU64 uint64

func (f *flexU64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexU64(v)
	return nil
}

// Uint is the bitfield as a uint64.
func (f flexU64) Uint() uint64 { return uint64(f) }

var codeRe = regexp.MustCompile(`^[A-Za-z0-9]{2,64}$`)

// ParseCode takes what someone pasted - a bare code, discord.new/CODE, or a
// discord.com/template/CODE link (any Discord host) - and returns the code.
func ParseCode(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ErrInvalidCode
	}
	if codeRe.MatchString(s) {
		return s, nil
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", ErrInvalidCode
	}
	host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	var code string
	switch host {
	case "discord.new":
		if len(parts) == 1 {
			code = parts[0]
		}
	case "discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com":
		if len(parts) == 2 && parts[0] == "template" {
			code = parts[1]
		}
	}
	if !codeRe.MatchString(code) {
		return "", ErrInvalidCode
	}
	return code, nil
}

const (
	// DefaultBaseURL is Discord's API.
	DefaultBaseURL = "https://discord.com/api/v10"
	fetchTimeout   = 10 * time.Second
	// maxBody bounds a template: 500 channels with tags and overwrites is well under this.
	maxBody  = 4 << 20
	cacheTTL = 10 * time.Minute
	cacheMax = 256
)

type cached struct {
	t   *Template
	exp time.Time
}

// Client fetches templates. A preview and the create that follows it a minute later ask for
// the same code, so answers are kept for ten minutes.
type Client struct {
	BaseURL string
	http    *http.Client
	mu      sync.Mutex
	cache   map[string]cached
}

// NewClient returns a client for Discord's API.
func NewClient() *Client {
	return &Client{
		BaseURL: DefaultBaseURL,
		http: &http.Client{
			Timeout: fetchTimeout,
			// The endpoint does not redirect; don't follow one anywhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cache: map[string]cached{},
	}
}

// Fetch returns the template for code (already validated by ParseCode).
func (c *Client) Fetch(ctx context.Context, code string) (*Template, error) {
	if !codeRe.MatchString(code) {
		return nil, ErrInvalidCode
	}
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.cache[code]; ok && now.Before(e.exp) {
		c.mu.Unlock()
		return e.t, nil
	}
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/guilds/templates/"+code, nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "StrafeChat (https://github.com/StrafeChat, 1)")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, ErrUnavailable
	}
	var t Template
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if t.Code == "" {
		t.Code = code
	}

	c.mu.Lock()
	if len(c.cache) >= cacheMax {
		for k, e := range c.cache {
			if now.After(e.exp) || len(c.cache) >= cacheMax {
				delete(c.cache, k)
			}
		}
	}
	c.cache[code] = cached{t: &t, exp: now.Add(cacheTTL)}
	c.mu.Unlock()
	return &t, nil
}
