package botstats

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

const (
	// MaxDays is the most an owner can look back; totals are kept a day longer.
	MaxDays = 90
	// countEvery is how often every bot's spaces are counted, countFresh how old a count its
	// owner may be shown.
	countEvery = 6 * time.Hour
	countFresh = 5 * time.Minute
	// counter is the writer of the space counts, which are not one process's.
	counter = "count"
)

var ErrDays = errors.New("days must be 7, 30 or 90")

// Spaces is what this module needs to know of the spaces a bot is in.
type Spaces interface {
	CountMembers(ctx context.Context, spaceID int64) (int, error)
	// Origin is the instance a space lives on, "" for this one.
	Origin(ctx context.Context, spaceID int64) string
}

type Service struct {
	store  Store
	apps   *applications.Service
	users  auth.UserRepository
	spaces Spaces
	redis  *redis.Client
	prefix string
	now    func() time.Time
}

func NewService(store Store, apps *applications.Service, users auth.UserRepository, spaces Spaces, rdb *redis.Client, prefix string) *Service {
	return &Service{store: store, apps: apps, users: users, spaces: spaces, redis: rdb, prefix: prefix, now: time.Now}
}

// Day is one day's totals. Spaces and Members are null on a day nobody counted them.
type Day struct {
	Date        string `json:"date"`
	Spaces      *int64 `json:"spaces"`
	Members     *int64 `json:"members"`
	Commands    int64  `json:"commands"`
	Answered    int64  `json:"answered"`
	Missed      int64  `json:"missed"`
	Presses     int64  `json:"presses"`
	Requests    int64  `json:"requests"`
	Refused     int64  `json:"refused"`
	Disconnects int64  `json:"disconnects"`
}

// Command is how one command did over the whole time asked for. The empty name is the ones past
// what is kept apart in a day.
type Command struct {
	Name     string `json:"name"`
	Uses     int64  `json:"uses"`
	Answered int64  `json:"answered"`
	Missed   int64  `json:"missed"`
}

// Instance is one instance's share. Uses is commands, buttons, menus and forms.
type Instance struct {
	Domain  string `json:"domain"` // "" is this one
	Spaces  int64  `json:"spaces"`
	Members int64  `json:"members"`
	Uses    int64  `json:"uses"`
}

type Status struct {
	Status int   `json:"status"`
	Count  int64 `json:"count"`
}

type Connections struct {
	Online  bool  `json:"online"`
	Opened  int64 `json:"opened"`
	Closed  int64 `json:"closed"`
	Lost    int64 `json:"lost"`
	Dropped int64 `json:"dropped"` // by the instance
}

// Stats is what an owner sees. Days runs from the first asked for to today, none left out.
type Stats struct {
	Days        []Day       `json:"days"`
	Commands    []Command   `json:"commands"`
	Instances   []Instance  `json:"instances"`
	Refusals    []Status    `json:"refusals"`
	Connections Connections `json:"connections"`
}

// Of is the last days of the bot of an application, for the application's owner.
func (s *Service) Of(ctx context.Context, ownerID, appID int64, days int) (*Stats, error) {
	if days != 7 && days != 30 && days != MaxDays {
		return nil, ErrDays
	}
	app, err := s.apps.Get(ctx, ownerID, appID)
	if err != nil {
		return nil, err
	}
	bot, err := s.apps.BotUser(ctx, app)
	if err != nil {
		return nil, err
	}
	if bot == nil {
		return nil, applications.ErrNoBot
	}
	if cluster.Claim(ctx, s.redis, s.prefix, "bot-stats:"+strconv.FormatInt(bot.ID, 10), countFresh) {
		if err := s.count(ctx, bot); err != nil {
			logger.Err("botstats", err, map[string]any{"stage": "count", "bot": bot.ID})
		}
	}
	now := s.now()
	rows, err := s.store.Since(ctx, bot.ID, dayOf(now.AddDate(0, 0, 1-days)))
	if err != nil {
		return nil, err
	}
	out := sum(rows, now, days)
	out.Connections.Online = bot.Presence.Online
	return out, nil
}

// sum adds the rows of the days up to now together.
func sum(rows []Row, now time.Time, days int) *Stats {
	out := &Stats{Days: make([]Day, days), Commands: []Command{}, Instances: []Instance{}, Refusals: []Status{}}
	at := map[string]*Day{}
	for i := range out.Days {
		out.Days[i].Date = dayOf(now.AddDate(0, 0, i+1-days))
		at[out.Days[i].Date] = &out.Days[i]
	}
	commands := map[string]*Command{}
	command := func(name string) *Command {
		if commands[name] == nil {
			commands[name] = &Command{Name: name}
		}
		return commands[name]
	}
	instances := map[string]*Instance{}
	instance := func(domain string) *Instance {
		if instances[domain] == nil {
			instances[domain] = &Instance{Domain: domain}
		}
		return instances[domain]
	}
	refusals := map[int]int64{}
	// Spaces and members are how many there are, not how many more: the last count is the one
	// that says where a bot is now.
	counted := ""
	for _, r := range rows {
		if r.Kind == kindSpaces && r.Day > counted && at[r.Day] != nil {
			counted = r.Day
		}
	}
	for _, r := range rows {
		d := at[r.Day]
		if d == nil {
			continue
		}
		switch r.Kind {
		case KindCommand:
			d.Commands += r.Count
			command(r.Name).Uses += r.Count
		case KindAnswered:
			d.Answered += r.Count
			command(r.Name).Answered += r.Count
		case KindMissed:
			d.Missed += r.Count
			command(r.Name).Missed += r.Count
		case KindPress:
			d.Presses += r.Count
		case KindFrom:
			instance(r.Name).Uses += r.Count
		case KindRequest:
			d.Requests += r.Count
			if status, err := strconv.Atoi(r.Name); err == nil {
				d.Refused += r.Count
				refusals[status] += r.Count
			}
		case KindConnect:
			out.Connections.Opened += r.Count
		case KindDisconnect:
			d.Disconnects += r.Count
			switch r.Name {
			case stargate.EndClosed:
				out.Connections.Closed += r.Count
			case stargate.EndServer:
				out.Connections.Dropped += r.Count
			default:
				out.Connections.Lost += r.Count
			}
		case kindSpaces:
			d.Spaces = plus(d.Spaces, r.Count)
			if r.Day == counted {
				instance(r.Name).Spaces += r.Count
			}
		case kindMembers:
			d.Members = plus(d.Members, r.Count)
			if r.Day == counted {
				instance(r.Name).Members += r.Count
			}
		}
	}
	for _, c := range commands {
		out.Commands = append(out.Commands, *c)
	}
	slices.SortFunc(out.Commands, func(a, b Command) int {
		return cmp.Or(cmp.Compare(b.Uses+b.Missed, a.Uses+a.Missed), cmp.Compare(a.Name, b.Name))
	})
	for _, i := range instances {
		if i.Spaces > 0 || i.Uses > 0 {
			out.Instances = append(out.Instances, *i)
		}
	}
	slices.SortFunc(out.Instances, func(a, b Instance) int {
		return cmp.Or(cmp.Compare(b.Spaces, a.Spaces), cmp.Compare(b.Uses, a.Uses), cmp.Compare(a.Domain, b.Domain))
	})
	for status, n := range refusals {
		out.Refusals = append(out.Refusals, Status{Status: status, Count: n})
	}
	slices.SortFunc(out.Refusals, func(a, b Status) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Status, b.Status))
	})
	return out
}

func plus(p *int64, n int64) *int64 {
	if p != nil {
		n += *p
	}
	return &n
}

// count writes how many spaces and people a bot has today, by instance.
func (s *Service) count(ctx context.Context, bot *auth.User) error {
	spaces, members := map[string]int64{"": 0}, map[string]int64{"": 0}
	for _, sid := range bot.Spaces {
		n, err := s.spaces.CountMembers(ctx, sid)
		if err != nil {
			return err
		}
		from := s.spaces.Origin(ctx, sid)
		spaces[from]++
		members[from] += int64(max(n-1, 0)) // not the bot itself
	}
	today := dayOf(s.now())
	// An instance it left since the last count today has none now.
	was, err := s.store.Since(ctx, bot.ID, today)
	if err != nil {
		return err
	}
	for _, r := range was {
		if r.Kind != kindSpaces {
			continue
		}
		if _, ok := spaces[r.Name]; !ok {
			spaces[r.Name], members[r.Name] = 0, 0
		}
	}
	for from, n := range spaces {
		if err := errors.Join(
			s.store.Put(ctx, &Row{BotID: bot.ID, Day: today, Kind: kindSpaces, Name: from, Writer: counter, Count: n}),
			s.store.Put(ctx, &Row{BotID: bot.ID, Day: today, Kind: kindMembers, Name: from, Writer: counter, Count: members[from]}),
		); err != nil {
			return err
		}
	}
	return nil
}

// Start counts every bot's spaces a few times a day, in one process of the instance.
func (s *Service) Start(ctx context.Context) {
	safego.Go("botstats", func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if cluster.Claim(ctx, s.redis, s.prefix, "bot-stats", countEvery) {
					s.countAll(ctx)
				}
			}
		}
	})
}

func (s *Service) countAll(ctx context.Context) {
	bots, err := s.store.Bots(ctx)
	if err != nil {
		logger.Err("botstats", err, map[string]any{"stage": "bots"})
		return
	}
	for _, id := range bots {
		bot, err := s.users.GetByID(ctx, id)
		if err == nil && bot != nil && !bot.IsDeleted() {
			err = s.count(ctx, bot)
		}
		if err != nil {
			logger.Err("botstats", err, map[string]any{"stage": "count", "bot": id})
		}
	}
}
