package federation

import "context"

// What modules that federate on their own (connections) need of the engine, without it
// knowing their payloads: a signed request and answer, and the identity helpers.

// Ask sends a signed request to a peer and decodes its answer into out.
func (s *Service) Ask(ctx context.Context, domain, method, path string, body, out any) error {
	_, err := s.client.Do(ctx, domain, method, path, body, out)
	return err
}

// LocalDomain is this instance's federation domain.
func (s *Service) LocalDomain() string { return s.fcfg.Domain }

// ResolveFID maps a federated id to the local row that stands for it (the account itself, or
// the shadow of a remote one) and the instance it belongs to (LocalDomain for this one's).
func (s *Service) ResolveFID(ctx context.Context, fid string) (int64, string, error) {
	_, domain, err := ParseFID(fid)
	if err != nil {
		return 0, "", err
	}
	local, err := s.ResolveLocalID(ctx, fid)
	if err != nil {
		return 0, "", err
	}
	if s.IsLocalServer(domain) {
		domain = s.fcfg.Domain
	}
	return local, domain, nil
}
