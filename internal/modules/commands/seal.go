package commands

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// An answer only one person sees is kept nowhere, and neither is a form, so when its button is
// pressed or it is sent the server has nothing to look it up in. Instead whoever shows it gets
// it sealed: what the bot sent and for whom, signed by the bot's instance. The client hands the
// seal back unread, and only the instance that made it reads it. The person can read what is
// in it (they were shown it) but not change it.

const (
	// messageSealLife is how long the buttons of a private answer work. Its text goes when the
	// client is reloaded, so this is only a bound.
	messageSealLife = 24 * time.Hour
	formSealLife    = time.Hour
	// MaxSeal bounds what is worth decoding: five menus of 25 full options, and then some.
	MaxSeal = 256 << 10
)

const (
	sealMessage = "m"
	sealForm    = "f"
)

type sealed struct {
	Kind    string `json:"k"`
	Expires int64  `json:"x"`
	BotID   int64  `json:"b,string"`
	UserID  int64  `json:"u,string"`
	RoomID  int64  `json:"r,string"`
	// SourceID is the private message itself, or the message a form was opened from.
	SourceID        int64 `json:"m,string"`
	SourceEphemeral bool  `json:"e,omitempty"`
	// CommandType and CommandName are the command that opened a form, if one did.
	CommandType int                  `json:"t,omitempty"`
	CommandName string               `json:"n,omitempty"`
	Form        *Form                `json:"f,omitempty"`
	Components  []messages.Component `json:"c,omitempty"`
}

var sealEncoding = base64.RawURLEncoding

func sealWith(key []byte, v *sealed) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	body := sealEncoding.EncodeToString(raw)
	return body + "." + sealEncoding.EncodeToString(sealSum(key, body)), nil
}

func sealSum(key []byte, body string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte("strafe-interaction-seal-v1\n" + body))
	return h.Sum(nil)
}

// openSeal is what was sealed, nil when it was not by this key, is over or is another kind.
func openSeal(key []byte, seal, kind string, now time.Time) *sealed {
	if len(seal) > MaxSeal || len(key) == 0 {
		return nil
	}
	body, sum, ok := strings.Cut(seal, ".")
	given, err := sealEncoding.DecodeString(sum)
	if !ok || err != nil || !hmac.Equal(given, sealSum(key, body)) {
		return nil
	}
	raw, err := sealEncoding.DecodeString(body)
	var v sealed
	if err != nil || json.Unmarshal(raw, &v) != nil || v.Kind != kind || now.Unix() > v.Expires {
		return nil
	}
	return &v
}

func (s *Service) sealKey(ctx context.Context) ([]byte, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if len(s.key) == 0 {
		key, err := s.store.SealKey(ctx)
		if err != nil {
			return nil, err
		}
		s.key = key
	}
	return s.key, nil
}

func (s *Service) seal(ctx context.Context, i *Interaction, v *sealed, life time.Duration) (string, error) {
	key, err := s.sealKey(ctx)
	if err != nil {
		return "", err
	}
	v.BotID, v.UserID, v.RoomID, v.Expires = i.BotID, i.UserID, i.RoomID, time.Now().Add(life).Unix()
	return sealWith(key, v)
}

// unseal is what a use's seal holds, when it was made for this person, bot and room.
func (s *Service) unseal(ctx context.Context, u *Use, botID int64, seal, kind string) (*sealed, error) {
	key, err := s.sealKey(ctx)
	if err != nil {
		return nil, err
	}
	v := openSeal(key, seal, kind, time.Now())
	if v == nil || v.BotID != botID || v.UserID != u.User.ID || v.RoomID != u.Room.ID {
		return nil, nil
	}
	return v, nil
}
