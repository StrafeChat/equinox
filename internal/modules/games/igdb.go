package games

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
)

// IGDB (https://api-docs.igdb.com) is where a game's details come from. It is reached with
// a Twitch application's client credentials, by this server only: what IGDB learns is that
// this instance asked about a game's name - never who plays it, since lookups are cached and
// made on nobody's behalf in particular.

const (
	igdbTokenURL = "https://id.twitch.tv/oauth2/token"
	igdbGamesURL = "https://api.igdb.com/v4/games"
	// coverURL is IGDB's image CDN; t_cover_big is 264x374. Clients never load it: it goes
	// through the instance's image proxy.
	coverURL = "https://images.igdb.com/igdb/image/upload/t_cover_big/%s.jpg"

	igdbTimeout = 6 * time.Second
	// A page of ten games with their genres, platforms and companies is a few tens of KiB.
	igdbMaxBody = 1 << 20
	// IGDB allows four requests a second per client; this process keeps well inside it
	// (several API replicas share one client id).
	igdbInterval = 350 * time.Millisecond
	// A token is renewed this long before Twitch says it expires.
	tokenMargin = 5 * time.Minute
	// After a failed token request, Twitch is not asked again for this long.
	tokenRetryAfter = time.Minute

	userAgent = "Strafe/1.0 (+https://strafe.chat)"
)

var (
	// ErrNotConfigured: no IGDB credentials.
	ErrNotConfigured = errors.New("game details are not configured")
	// ErrUpstream: IGDB or Twitch failed, or answered something unusable. It carries no
	// upstream text.
	ErrUpstream = errors.New("game details are unavailable")
)

// igdbGame is the part of IGDB's game object the lookup asks for.
type igdbGame struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Slug             string `json:"slug"`
	Summary          string `json:"summary"`
	URL              string `json:"url"`
	FirstReleaseDate int64  `json:"first_release_date"`
	Cover            *struct {
		ImageID string `json:"image_id"`
	} `json:"cover"`
	Genres []struct {
		Name string `json:"name"`
	} `json:"genres"`
	Platforms []struct {
		Name         string `json:"name"`
		Abbreviation string `json:"abbreviation"`
	} `json:"platforms"`
	InvolvedCompanies []struct {
		Developer bool `json:"developer"`
		Company   *struct {
			Name string `json:"name"`
		} `json:"company"`
	} `json:"involved_companies"`
	AlternativeNames []struct {
		Name string `json:"name"`
	} `json:"alternative_names"`
}

// searcher finds the candidates for a game name. An interface so tests need no IGDB.
type searcher interface {
	search(ctx context.Context, name string) ([]igdbGame, error)
}

// igdbClient is the real searcher: a token from Twitch, then IGDB's /games search.
type igdbClient struct {
	clientID, secret string
	tokenURL         string
	gamesURL         string
	http             *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	// failedUntil: a token request failed (wrong credentials, Twitch down); until then
	// lookups fail at once instead of asking Twitch again on every miss.
	failedUntil time.Time

	// pace spaces requests igdbInterval apart.
	paceMu sync.Mutex
	last   time.Time
}

func newIGDBClient(clientID, secret string) *igdbClient {
	return &igdbClient{
		clientID: clientID, secret: secret,
		tokenURL: igdbTokenURL, gamesURL: igdbGamesURL,
		http: &http.Client{
			Timeout: igdbTimeout,
			// Neither endpoint redirects; following one would carry the credentials along.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// accessToken is the cached app token, fetched (again) when missing, near its expiry, or
// when force says IGDB refused the one held.
func (c *igdbClient) accessToken(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.token != "" && time.Now().Before(c.expires) {
		return c.token, nil
	}
	if time.Now().Before(c.failedUntil) {
		return "", ErrUpstream
	}
	tok, err := c.fetchToken(ctx)
	if err != nil {
		if ctx.Err() == nil { // a caller that gave up says nothing about Twitch
			c.failedUntil = time.Now().Add(tokenRetryAfter)
		}
		return "", err
	}
	return tok, nil
}

// fetchToken asks Twitch for an app token. Caller holds c.mu.
func (c *igdbClient) fetchToken(ctx context.Context) (string, error) {
	// The secret goes in the body, never the URL: net/http puts the URL in its errors.
	form := url.Values{"client_id": {c.clientID}, "client_secret": {c.secret}, "grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)
	res, err := c.http.Do(req)
	if err != nil {
		logger.Warn("games", "twitch token request failed: %v", scrubErr(err))
		return "", ErrUpstream
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		logger.Warn("games", "twitch token request answered %d (check IGDB_CLIENT_ID / IGDB_CLIENT_SECRET)", res.StatusCode)
		return "", ErrUpstream
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&tok); err != nil || tok.AccessToken == "" {
		logger.Warn("games", "twitch token response unusable")
		return "", ErrUpstream
	}
	life := time.Duration(tok.ExpiresIn) * time.Second
	if life <= tokenMargin {
		life = 2 * tokenMargin
	}
	c.token, c.expires = tok.AccessToken, time.Now().Add(life-tokenMargin)
	return c.token, nil
}

// paceWait holds a request until igdbInterval after the previous one.
func (c *igdbClient) paceWait(ctx context.Context) error {
	c.paceMu.Lock()
	wait := time.Until(c.last.Add(igdbInterval))
	if wait < 0 {
		wait = 0
	}
	c.last = time.Now().Add(wait)
	c.paceMu.Unlock()
	if wait == 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// igdbFields is what a lookup asks of each game. Editions, ports and DLC have a
// version_parent and are left out, so "Minecraft" finds the game and not a bundle.
const igdbFields = "fields name,slug,summary,url,first_release_date,cover.image_id,genres.name," +
	"platforms.name,platforms.abbreviation,involved_companies.developer,involved_companies.company.name," +
	"alternative_names.name; where version_parent = null; limit 10;"

// apicalypseString quotes s for an Apicalypse search: the language has no escape for a
// double quote, so quotes and backslashes are dropped (a game name loses nothing by it).
func apicalypseString(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 0x20 {
			return -1
		}
		return r
	}, s)
	return `"` + s + `"`
}

func (c *igdbClient) search(ctx context.Context, name string) ([]igdbGame, error) {
	body := "search " + apicalypseString(name) + "; " + igdbFields
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.accessToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		if err := c.paceWait(ctx); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.gamesURL, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Client-ID", c.clientID)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", userAgent)
		res, err := c.http.Do(req)
		if err != nil {
			logger.Warn("games", "igdb request failed: %v", scrubErr(err))
			return nil, ErrUpstream
		}
		raw, rerr := io.ReadAll(io.LimitReader(res.Body, igdbMaxBody+1))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue // the token was revoked or expired early: one more try with a new one
		}
		if res.StatusCode != http.StatusOK {
			// The body is not logged: an error page may echo the request.
			logger.Warn("games", "igdb answered %d", res.StatusCode)
			return nil, ErrUpstream
		}
		if rerr != nil || len(raw) > igdbMaxBody {
			logger.Warn("games", "igdb response unreadable or too large")
			return nil, ErrUpstream
		}
		var out []igdbGame
		if err := json.Unmarshal(raw, &out); err != nil {
			logger.Warn("games", "igdb response is not a game list")
			return nil, ErrUpstream
		}
		return out, nil
	}
	return nil, ErrUpstream
}

// scrubErr is an error's cause without the URL net/http wraps it in (which holds nothing
// secret here, but a log line has no need of it either).
func scrubErr(err error) string {
	for {
		var ue *url.Error
		if !errors.As(err, &ue) || ue.Err == nil {
			break
		}
		err = ue.Err
	}
	return fmt.Sprint(err)
}
