package spaces

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// Which instances a space lets people in from (issue #89), beside the instance's own allow and
// block lists, which come first. The origin decides, on every way in (admits), for people and bots
// alike: a member's instance gets a copy of what they can read. A change says nothing about who is
// already there. They stay until someone removes them (RemoveOutsiders).

const (
	FederationAnyone    = 0
	FederationLocalOnly = 1 // only accounts of the instance hosting the space
	FederationListed    = 2 // those, and accounts of FederationInstances

	MaxFederationInstances = 100

	// outsiderBatch is how many members one RemoveOutsiders call removes: each is a kick, with
	// everything a kick does.
	outsiderBatch = 50
)

var (
	ErrInstanceNotAdmitted      = errors.New("this space does not let in accounts from that instance")
	ErrInvalidFederationPolicy  = errors.New("federation policy must be 0 (anyone), 1 (this instance only) or 2 (listed instances)")
	ErrInvalidFederationList    = fmt.Errorf("list 1-%d instances by their domains", MaxFederationInstances)
	ErrFederationListWithoutUse = errors.New("a list of instances needs federation policy 2")
)

type policyFederator interface {
	RemoteSpaceInstances(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]InstanceMembers, error)
	RemoteRemoveOutsiders(ctx context.Context, origin string, spaceID int64, user *auth.User) (*OutsidersRemoved, error)
}

// InstanceMembers is how many members a space has from one instance.
type InstanceMembers struct {
	Domain  string `json:"domain"`
	Members int    `json:"members"`
	Bots    int    `json:"bots"`
	// Admitted: more could join from there as the space is set up now.
	Admitted bool `json:"admitted"`
}

// OutsidersRemoved is what one RemoveOutsiders call did. Kept are those the caller may not remove
// (the owner, themselves, anyone who outranks them); Remaining are those left for another call,
// not looked at yet, so Kept is only complete once it is 0.
type OutsidersRemoved struct {
	Removed   int `json:"removed"`
	Kept      int `json:"kept"`
	Remaining int `json:"remaining"`
}

// Admits reports whether the space lets in accounts of an instance, "" being its own. A policy
// this version does not know admits nobody from elsewhere.
func (sp *Space) Admits(domain string) bool {
	switch {
	case domain == "" || sp.FederationPolicy == FederationAnyone:
		return true
	case sp.FederationPolicy == FederationListed:
		return slices.Contains(sp.FederationInstances, strings.ToLower(domain))
	}
	return false
}

// AdmittedInstances is the list as clients get it, never null.
func (sp *Space) AdmittedInstances() []string {
	if sp.FederationInstances == nil {
		return []string{}
	}
	return sp.FederationInstances
}

func homeOf(u *auth.User) string {
	if u != nil && u.IsRemote() {
		return u.HomeDomain
	}
	return ""
}

// admits is what everyone who is not a member yet has to pass, however they come: by invite,
// through Discover, added by an application, or a bot.
func (s *Service) admits(ctx context.Context, sp *Space, userID int64) error {
	if ban, err := s.repo.GetBan(ctx, sp.ID, userID); err != nil {
		return err
	} else if ban != nil {
		return ErrBanned
	}
	if sp.AgeRestricted {
		if err := s.checkAge(ctx, userID); err != nil {
			return err
		}
	}
	if sp.FederationPolicy == FederationAnyone {
		return nil
	}
	u, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil || !sp.Admits(homeOf(u)) {
		return ErrInstanceNotAdmitted
	}
	return nil
}

var instanceDomainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?)*(:[0-9]{1,5})?$`)

// CleanInstances is a list of domains as it is stored: lowercase, sorted, each once, without own.
func CleanInstances(list []string, own string) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, d := range list {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || d == own {
			continue
		}
		if len(d) > 253 || !instanceDomainRe.MatchString(d) {
			return nil, ErrInvalidFederationList
		}
		out = append(out, d)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > MaxFederationInstances {
		return nil, ErrInvalidFederationList
	}
	return out, nil
}

// patchFederationPolicy is the policy's part of PatchSpace. The two fields are one setting: a list
// is kept only while it is in use.
func (s *Service) patchFederationPolicy(sp *Space, in *PatchSpaceInput, set map[string]any, changes map[string]change) error {
	if in.FederationPolicy == nil && in.FederationInstances == nil {
		return nil
	}
	policy, list := sp.FederationPolicy, sp.FederationInstances
	if in.FederationPolicy != nil {
		policy = *in.FederationPolicy
	}
	if policy < FederationAnyone || policy > FederationListed {
		return ErrInvalidFederationPolicy
	}
	if in.FederationInstances != nil {
		cleaned, err := CleanInstances(*in.FederationInstances, s.localDomain())
		if err != nil {
			return err
		}
		list = cleaned
	}
	if policy != FederationListed {
		if in.FederationInstances != nil && len(list) > 0 {
			return ErrFederationListWithoutUse
		}
		list = nil
	} else if len(list) == 0 {
		return ErrInvalidFederationList
	}
	if policy != sp.FederationPolicy {
		set["federation_policy"] = policy
		diff(changes, "federation_policy", sp.FederationPolicy, policy)
	}
	if !slices.Equal(list, sp.FederationInstances) {
		set["federation_instances"] = list
		diff(changes, "federation_instances", strings.Join(sp.FederationInstances, ", "), strings.Join(list, ", "))
	}
	return nil
}

// SpaceInstances counts a space's members by instance, the most first after the space's own.
// Requires Manage Space.
func (s *Service) SpaceInstances(ctx context.Context, actorID, spaceID int64) ([]InstanceMembers, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteSpaceInstances(ctx, origin, spaceID, actor)
	}
	if err := s.require(ctx, actorID, spaceID, permissions.PermManageSpace); err != nil {
		return nil, err
	}
	sp, users, err := s.membersWithUsers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	own := s.localDomain()
	by := map[string]*InstanceMembers{"": {Domain: own, Admitted: true}}
	for _, u := range users {
		d := homeOf(u)
		row := by[d]
		if row == nil {
			row = &InstanceMembers{Domain: d, Admitted: sp.Admits(d)}
			by[d] = row
		}
		if u.Bot {
			row.Bots++
		} else {
			row.Members++
		}
	}
	out := make([]InstanceMembers, 0, len(by))
	for _, row := range by {
		out = append(out, *row)
	}
	slices.SortFunc(out, func(a, b InstanceMembers) int {
		switch {
		case a.Domain == own:
			return -1
		case b.Domain == own:
			return 1
		case a.Members+a.Bots != b.Members+b.Bots:
			return b.Members + b.Bots - a.Members - a.Bots
		}
		return strings.Compare(a.Domain, b.Domain)
	})
	return out, nil
}

// RemoveOutsiders kicks members the space would not let in today, a batch at a time: call it until
// nothing remains. Requires Kick Members, and only removes who the caller could kick.
func (s *Service) RemoveOutsiders(ctx context.Context, actorID, spaceID int64) (*OutsidersRemoved, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteRemoveOutsiders(ctx, origin, spaceID, actor)
	}
	if err := s.require(ctx, actorID, spaceID, permissions.PermKickMembers); err != nil {
		return nil, err
	}
	sp, users, err := s.membersWithUsers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	out := &OutsidersRemoved{}
	for _, u := range users {
		if sp.Admits(homeOf(u)) {
			continue
		}
		if u.ID == actorID || u.ID == sp.OwnerID {
			out.Kept++
			continue
		}
		if out.Removed == outsiderBatch {
			out.Remaining++
			continue
		}
		if err := s.canModerateMember(ctx, spaceID, actorID, u.ID, permissions.PermKickMembers); err != nil {
			switch {
			case errors.Is(err, ErrRoleHierarchy):
				out.Kept++
				continue
			case errors.Is(err, ErrNotMember): // gone meanwhile
				continue
			}
			return nil, err
		}
		if err := s.kick(ctx, actorID, spaceID, u.ID, map[string]change{"instance": {New: u.HomeDomain}}); err != nil {
			return nil, err
		}
		out.Removed++
	}
	return out, nil
}

func (s *Service) require(ctx context.Context, actorID, spaceID, perm int64) error {
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !permissions.Has(base, perm) && !permissions.Has(base, permissions.PermAdministrator) {
		return ErrMissingPerm
	}
	return nil
}

func (s *Service) membersWithUsers(ctx context.Context, spaceID int64) (*Space, []*auth.User, error) {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	if sp == nil {
		return nil, nil, ErrSpaceNotFound
	}
	rows, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, 0, len(rows))
	for _, m := range rows {
		ids = append(ids, m.UserID)
	}
	users, err := s.userRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	return sp, slices.DeleteFunc(slices.Clone(users), func(u *auth.User) bool { return u == nil }), nil
}

// InvitePreviewFor is GetInvitePreview for another instance, saying whether its people may join.
func (s *Service) InvitePreviewFor(ctx context.Context, domain, code string) (*InvitePreview, error) {
	p, err := s.GetInvitePreview(ctx, code)
	if err == nil {
		p.Closed = !p.Space.Admits(domain)
	}
	return p, err
}
