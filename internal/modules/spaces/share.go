package spaces

import "context"

// ShareSpace reports whether two accounts are both members of at least one space, for
// PM_POLICY=shared and for who a bot may PM (rooms.SharedSpaceChecker).
func (s *Service) ShareSpace(ctx context.Context, a, b int64) (bool, error) {
	la, err := s.ListSpacesForUser(ctx, a)
	if err != nil || len(la) == 0 {
		return false, err
	}
	lb, err := s.ListSpacesForUser(ctx, b)
	if err != nil {
		return false, err
	}
	set := make(map[int64]struct{}, len(la))
	for _, m := range la {
		set[m.SpaceID] = struct{}{}
	}
	for _, m := range lb {
		if _, ok := set[m.SpaceID]; ok {
			return true, nil
		}
	}
	return false, nil
}
