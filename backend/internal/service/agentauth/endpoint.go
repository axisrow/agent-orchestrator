package agentauth

import (
	"context"
	"errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

func (s *Service) requireEndpointTarget(ctx context.Context, id string) error {
	if _, ok := harnessendpoint.Lookup(id); !ok {
		return apierr.Invalid("AGENT_ENDPOINT_UNSUPPORTED", "This agent does not support a custom endpoint.", nil)
	}
	if s.agents == nil {
		return apierr.Unavailable("AGENT_ENDPOINT_UNAVAILABLE", "Agent lookup is unavailable.")
	}
	if bin, err := s.agents.ResolveAgentBinary(ctx, id); err != nil || bin == "" {
		return apierr.Conflict("AGENT_NOT_INSTALLED", "Install this agent on the selected host first.", nil)
	}
	return nil
}

// Endpoint returns only the non-secret profile held by this installation.
func (s *Service) Endpoint(ctx context.Context, id string) (harnessendpoint.Status, error) {
	if err := s.requireEndpointTarget(ctx, id); err != nil {
		return harnessendpoint.Status{}, err
	}
	status, err := s.Endpoints.Status(id)
	return status, endpointError(err)
}

// SetEndpoint publishes a complete profile. Catalog discovery is always explicit.
func (s *Service) SetEndpoint(ctx context.Context, id string, in harnessendpoint.Input) (harnessendpoint.Status, error) {
	if err := s.requireEndpointTarget(ctx, id); err != nil {
		return harnessendpoint.Status{}, err
	}
	status, err := s.Endpoints.Save(ctx, id, in)
	if err == nil {
		s.invalidateEndpointAuthentication(id)
	}
	return status, endpointError(err)
}

// ClearEndpoint restores native resolution without resuming or restarting sessions.
func (s *Service) ClearEndpoint(ctx context.Context, id string) (harnessendpoint.Status, error) {
	if err := ctx.Err(); err != nil {
		return harnessendpoint.Status{}, err
	}
	status, err := s.Endpoints.Delete(id)
	if err == nil {
		s.invalidateEndpointAuthentication(id)
	}
	return status, endpointError(err)
}

// EndpointModels previews a catalog without changing the saved selection.
func (s *Service) EndpointModels(ctx context.Context, id string, in harnessendpoint.Input) ([]string, error) {
	if err := s.requireEndpointTarget(ctx, id); err != nil {
		return nil, err
	}
	ids, err := s.Endpoints.ListModels(ctx, id, in)
	return ids, endpointError(err)
}

func (s *Service) invalidateEndpointAuthentication(id string) {
	if a, ok := s.agents.(interface{ InvalidateAgentAuthentication(string) }); ok {
		a.InvalidateAgentAuthentication(id)
	}
}

func endpointError(err error) error {
	var invalid *harnessendpoint.ValidationError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &invalid):
		return apierr.Invalid("AGENT_ENDPOINT_INVALID", invalid.Message, nil)
	case errors.Is(err, harnessendpoint.ErrUnsupported):
		return apierr.Invalid("AGENT_ENDPOINT_UNSUPPORTED", harnessendpoint.ErrUnsupported.Error(), nil)
	case errors.Is(err, harnessendpoint.ErrCredential):
		return apierr.Unavailable("AGENT_ENDPOINT_CREDENTIAL", harnessendpoint.ErrCredential.Error())
	case errors.Is(err, harnessendpoint.ErrCredentialMissing):
		return apierr.Unavailable("AGENT_ENDPOINT_CREDENTIAL_MISSING", harnessendpoint.ErrCredentialMissing.Error())
	case errors.Is(err, harnessendpoint.ErrKeyRejected):
		return apierr.Invalid("AGENT_ENDPOINT_KEY_REJECTED", harnessendpoint.ErrKeyRejected.Error(), nil)
	case errors.Is(err, harnessendpoint.ErrListingForbidden):
		return apierr.Forbidden("AGENT_ENDPOINT_CATALOG_FORBIDDEN", harnessendpoint.ErrListingForbidden.Error())
	case errors.Is(err, harnessendpoint.ErrNoModelListing):
		return apierr.NotFound("AGENT_ENDPOINT_NO_CATALOG", harnessendpoint.ErrNoModelListing.Error())
	case errors.Is(err, harnessendpoint.ErrListingFailed):
		return apierr.Unavailable("AGENT_ENDPOINT_CATALOG_FAILED", harnessendpoint.ErrListingFailed.Error())
	default:
		return apierr.Unavailable("AGENT_ENDPOINT_UNAVAILABLE", harnessendpoint.ErrUnavailable.Error())
	}
}
