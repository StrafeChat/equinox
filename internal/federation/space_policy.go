package federation

import (
	"context"
	"encoding/json"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Which instances a space lets accounts in from (spaces/service_federation_policy.go) is decided
// and enforced at its origin. Mirrors carry a copy to show, and their managers count and remove
// members through instances.* of /spaces/manage.

type manageInstances struct {
	Instances []spaces.InstanceMembers `json:"instances"`
}

func (s *Service) runPolicyOp(ctx context.Context, op string, actor *auth.User, spaceID int64, _ json.RawMessage) (any, error) {
	if op == "instances.list" {
		list, err := s.spaceSvc.SpaceInstances(ctx, actor.ID, spaceID)
		if err != nil {
			return nil, err
		}
		return manageInstances{Instances: list}, nil
	}
	return s.spaceSvc.RemoveOutsiders(ctx, actor.ID, spaceID)
}

func (s *Service) askPolicy(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, result any) error {
	err := s.manage(ctx, origin, spaceID, user, op, nil, result)
	if isUnknownAction(err) {
		return spaces.ErrOriginLacksOperation
	}
	return err
}

func (s *Service) RemoteSpaceInstances(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]spaces.InstanceMembers, error) {
	res := manageInstances{Instances: []spaces.InstanceMembers{}}
	err := s.askPolicy(ctx, origin, spaceID, user, "instances.list", &res)
	return res.Instances, err
}

func (s *Service) RemoteRemoveOutsiders(ctx context.Context, origin string, spaceID int64, user *auth.User) (*spaces.OutsidersRemoved, error) {
	var res spaces.OutsidersRemoved
	err := s.askPolicy(ctx, origin, spaceID, user, "instances.remove_outsiders", &res)
	return &res, err
}

// SpacePolicy is what decides who may join, on the wire. An origin older than a field sends none.
type SpacePolicy struct {
	FederationPolicy *int `json:"federation_policy,omitempty"`
	// Only for spaces.FederationListed.
	FederationInstances []string `json:"federation_instances,omitempty"`
	// AgeRestricted: every room is for adults only. The origin cannot tell who is one, so each
	// instance refuses its own young people (spaces/age.go).
	AgeRestricted *bool `json:"age_restricted,omitempty"`
}

func policyToWire(sp *spaces.Space) SpacePolicy {
	policy, restricted := sp.FederationPolicy, sp.AgeRestricted
	return SpacePolicy{FederationPolicy: &policy, FederationInstances: sp.FederationInstances, AgeRestricted: &restricted}
}

// read is the origin's setting as a mirror keeps it. One it cannot read is kept as closed, which
// is only shown: the origin is who lets people in.
func (w SpacePolicy) read() (int, []string) {
	if w.FederationPolicy == nil {
		return spaces.FederationAnyone, nil
	}
	policy := *w.FederationPolicy
	list, err := spaces.CleanInstances(w.FederationInstances, "")
	if err != nil || policy < spaces.FederationAnyone || policy > spaces.FederationListed {
		return spaces.FederationLocalOnly, nil
	}
	return policy, list
}
