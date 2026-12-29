package federation

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func TestFederationPolicyOnTheWire(t *testing.T) {
	ctx := context.Background()
	s, _ := rpOrigin()
	sp := &spaces.Space{ID: rpSpace, OwnerID: rpOwner, EveryoneRoleID: rpEveryone, FederationPolicy: spaces.FederationListed, FederationInstances: []string{"b.example"}}
	info := s.spaceInfo(ctx, sp)
	var got spaces.Space
	s.applySpaceInfo(ctx, &got, "a.example", info)
	if got.FederationPolicy != spaces.FederationListed || !slices.Equal(got.FederationInstances, sp.FederationInstances) {
		t.Errorf("%d %v", got.FederationPolicy, got.FederationInstances)
	}
	// An origin that says nothing leaves the copy alone; one that says something unknown is shown
	// as closed.
	info.FederationPolicy, info.FederationInstances = nil, nil
	s.applySpaceInfo(ctx, &got, "a.example", info)
	if got.FederationPolicy != spaces.FederationListed {
		t.Errorf("an older origin changed it to %d", got.FederationPolicy)
	}
	future := 7
	info.FederationPolicy = &future
	s.applySpaceInfo(ctx, &got, "a.example", info)
	if got.FederationPolicy != spaces.FederationLocalOnly || got.FederationInstances != nil {
		t.Errorf("unknown: %d %v", got.FederationPolicy, got.FederationInstances)
	}
}

func TestAnOlderOriginDoesNotPretendToHaveThePolicy(t *testing.T) {
	policy := spaces.FederationLocalOnly
	in := &spaces.PatchSpaceInput{FederationPolicy: &policy}
	for name, answer := range map[string]fiber.Handler{
		"refused as nothing": func(c fiber.Ctx) error {
			return c.Status(400).JSON(fiber.Map{"error": spaces.ErrNothingToPatch.Error()})
		},
		"ignored": func(c fiber.Ctx) error { return c.JSON(SpaceManageReply{Events: []RelayEvent{}}) },
	} {
		app := fiber.New()
		app.Post(BasePath+"/spaces/manage", answer)
		s, _ := resyncFixture(t, app, false)
		if _, err := s.RemotePatchSpace(context.Background(), "a.example", rpMirror, &auth.User{ID: 40}, in); !errors.Is(err, spaces.ErrOriginLacksOperation) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
