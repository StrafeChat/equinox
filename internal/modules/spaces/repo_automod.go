package spaces

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/automod"
)

// AutomodStore keeps a space's own automod rules (service_automod.go).
type AutomodStore interface {
	// GetAutomodRules is the rules and their rev, 0 when the space never had any.
	GetAutomodRules(ctx context.Context, spaceID int64) ([]automod.Rule, int64, error)
	// PutAutomodRules replaces what was there at rev was; false means somebody else has.
	PutAutomodRules(ctx context.Context, spaceID, was, rev int64, rules []automod.Rule) (bool, error)
}

func (r *repo) GetAutomodRules(ctx context.Context, spaceID int64) ([]automod.Rule, int64, error) {
	var rev int64
	var raw string
	err := r.cql(ctx, "SELECT rev, rules FROM space_automod WHERE space_id = ?", spaceID).Scan(&rev, &raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var rules []automod.Rule
	if raw != "" {
		err = json.Unmarshal([]byte(raw), &rules)
	}
	return rules, rev, err
}

func (r *repo) PutAutomodRules(ctx context.Context, spaceID, was, rev int64, rules []automod.Rule) (bool, error) {
	raw, err := json.Marshal(rules)
	if err != nil {
		return false, err
	}
	if was == 0 {
		return r.cql(ctx, "INSERT INTO space_automod (space_id, rev, rules) VALUES (?, ?, ?) IF NOT EXISTS", spaceID, rev, string(raw)).
			MapScanCAS(map[string]any{})
	}
	return r.cql(ctx, "UPDATE space_automod SET rev = ?, rules = ? WHERE space_id = ? IF rev = ?", rev, string(raw), spaceID, was).
		MapScanCAS(map[string]any{})
}
