package automod

// Set is a space's rules, ready to judge messages. It never changes, so messages share one.
type Set struct {
	rules []compiled
}

type compiled struct {
	Rule
	words   *wordList
	domains domainList
}

// Compile leaves out the rules that are off.
func Compile(rules []Rule) *Set {
	s := &Set{}
	for _, r := range rules {
		if !r.Enabled || actionRank[r.Action] == 0 {
			continue
		}
		c := compiled{Rule: r}
		switch r.Kind {
		case KindWords:
			c.words = compileWords(r.Entries)
		case KindLinks:
			c.domains = compileDomains(r.Entries)
		default:
			continue
		}
		s.rules = append(s.rules, c)
	}
	return s
}

// Empty: nothing can break these rules.
func (s *Set) Empty() bool { return s == nil || len(s.rules) == 0 }

// Input is a message as the rules see it.
type Input struct {
	Text string
	// Roles are the sender's role ids, Rooms the tags of the room and of the room a thread is in.
	Roles, Rooms []string
	// Own are the hosts of this instance: a links rule that allows only some still allows these,
	// or nobody could link to a message.
	Own []string
}

// Hit is a rule that was broken. Found is the entry, or the host no entry allows; never the
// message.
type Hit struct {
	Rule  *Rule
	Found string
}

// Refuses: the message is not to be sent.
func (h *Hit) Refuses() bool { return h != nil && h.Rule.Action != ActionWarn }

// Check is the broken rule with the strongest action, or nil.
func (s *Set) Check(in Input) *Hit {
	if s.Empty() || in.Text == "" {
		return nil
	}
	t := &text{raw: in.Text}
	var best *Hit
	for i := range s.rules {
		r := &s.rules[i]
		if best != nil && actionRank[r.Action] <= actionRank[best.Rule.Action] {
			continue
		}
		if r.exempts(in.Roles, in.Rooms) {
			continue
		}
		if found, broken := r.broken(t, in.Own); broken {
			best = &Hit{Rule: &r.Rule, Found: found}
		}
	}
	return best
}

func (r *compiled) broken(t *text, own []string) (string, bool) {
	if r.words != nil {
		if i := r.words.find(t); i >= 0 {
			return r.Entries[i], true
		}
		return "", false
	}
	if r.AllowOnly {
		for _, l := range t.linkList() {
			h := linkHost(l)
			if r.domains.covers(h) < 0 && !contains(own, h) {
				return h, true
			}
		}
		return "", false
	}
	for _, l := range t.linkList() {
		if i := r.domains.covers(linkHost(l)); i >= 0 {
			return r.Entries[i], true
		}
	}
	for _, h := range t.bare() {
		if i := r.domains.covers(h); i >= 0 {
			return r.Entries[i], true
		}
	}
	return "", false
}

func contains(hosts []string, h string) bool {
	for _, v := range hosts {
		if h != "" && v == h {
			return true
		}
	}
	return false
}

// text is a message with what the rules read out of it, worked out once and only when asked.
type text struct {
	raw       string
	folded    string
	read      [][]string
	links     []string
	hasLinks  bool
	inLinks   []string
	hasInLink bool
	hosts     []string
	hasHosts  bool
}

func (t *text) readings() [][]string {
	if t.read == nil {
		t.folded = foldText(t.raw)
		t.read = readings(t.folded)
	}
	return t.read
}

func (t *text) linkList() []string {
	if !t.hasLinks {
		t.links, t.hasLinks = linkRe.FindAllString(t.raw, -1), true
	}
	return t.links
}

func (t *text) linkWords() []string {
	if !t.hasInLink {
		t.inLinks, t.hasInLink = linkWords(t.linkList()), true
	}
	return t.inLinks
}

func (t *text) bare() []string {
	if !t.hasHosts {
		t.hosts, t.hasHosts = bareDomains(t.raw), true
	}
	return t.hosts
}
