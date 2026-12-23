package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
)

// Sentinel errors returned by Registry dispatch and validation.
var (
	// ErrUnauthorized indicates a caller attempted to invoke a tool or stage an
	// action outside their authorized Role.
	ErrUnauthorized = errors.New("copilot: unauthorized for role")

	// ErrUnknownTool indicates the model requested a tool name not registered
	// in the Registry.
	ErrUnknownTool = errors.New("copilot: unknown tool")

	// ErrInvalidArguments indicates tool arguments failed JSON decoding or
	// schema/domain validation.
	ErrInvalidArguments = errors.New("copilot: invalid arguments")
)

// ToolHandler executes one registered copilot tool and returns a JSON-serializable
// result payload.
type ToolHandler func(ctx context.Context, execCtx ExecContext, args json.RawMessage) (any, error)

// ToolSpec defines a single tool exposed to the /copilot model.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  json.RawMessage
	// DefinitionForRole optionally builds a role-scoped (description, parameters)
	// pair for ToolsFor(role). Used by shared tools like propose_plan whose
	// allowed action enum and parameter reference differ between RoleDM and RolePlayer.
	DefinitionForRole func(role Role) (description string, parameters json.RawMessage)
	// AllowedRole restricts this tool to a specific Role when non-empty (e.g.
	// RoleDM). Empty means available to both RolePlayer and RoleDM.
	AllowedRole Role
	Handler     ToolHandler
}

// Registry holds the RBAC-enforced set of tools available to /copilot sessions.
type Registry struct {
	store Store
	now   func() time.Time
	specs []ToolSpec
	byKey map[string]ToolSpec
}

// NewRegistry constructs a Registry wired to store with all built-in read and
// plan-staging tools. If nowFn is nil, time.Now is used.
func NewRegistry(store Store, nowFn func() time.Time) *Registry {
	r := NewReadOnlyRegistry(store, nowFn)
	r.registerPlanTools()
	return r
}

// NewReadOnlyRegistry constructs a Registry wired to store with only the
// read-only inspection tools registered (omitting propose_plan). Used by the
// read-only copilot runtime (#105) so mutations cannot be staged or executed
// until confirmation cards are wired.
func NewReadOnlyRegistry(store Store, nowFn func() time.Time) *Registry {
	if nowFn == nil {
		nowFn = time.Now
	}
	r := &Registry{
		store: store,
		now:   nowFn,
		byKey: make(map[string]ToolSpec),
	}
	r.registerReadTools()
	return r
}

func (r *Registry) register(spec ToolSpec) {
	r.specs = append(r.specs, spec)
	r.byKey[spec.Name] = spec
}

// ToolsFor returns the OpenAI-compatible tool definitions permitted for role in
// deterministic registration order. Returns nil if role is invalid.
func (r *Registry) ToolsFor(role Role) []litellm.Tool {
	if !ValidRole(role) {
		return nil
	}
	out := make([]litellm.Tool, 0, len(r.specs))
	for _, spec := range r.specs {
		if spec.AllowedRole != "" && spec.AllowedRole != role {
			continue
		}
		desc := spec.Description
		params := spec.Parameters
		if spec.DefinitionForRole != nil {
			desc, params = spec.DefinitionForRole(role)
		}
		out = append(out, litellm.Tool{
			Type: "function",
			Function: litellm.ToolFunction{
				Name:        spec.Name,
				Description: desc,
				Parameters:  params,
			},
		})
	}
	return out
}

// Execute validates role authorization and dispatches a single model ToolCall.
// It rejects hallucinated DM tool calls from RolePlayer before invoking any
// handler, and bounds the returned JSON string to MaxToolResultRunes.
func (r *Registry) Execute(ctx context.Context, execCtx ExecContext, call litellm.ToolCall) (string, error) {
	if !ValidRole(execCtx.Role) {
		return "", fmt.Errorf("%w: unrecognized role %q", ErrUnauthorized, execCtx.Role)
	}
	spec, ok := r.byKey[call.Function.Name]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownTool, call.Function.Name)
	}
	if spec.AllowedRole != "" && spec.AllowedRole != execCtx.Role {
		return "", fmt.Errorf("%w: tool %q requires role %q (caller is %q)",
			ErrUnauthorized, spec.Name, spec.AllowedRole, execCtx.Role)
	}

	rawArgs := json.RawMessage(call.Function.Arguments)
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	if !json.Valid(rawArgs) {
		return "", fmt.Errorf("%w: tool %q arguments are not valid JSON", ErrInvalidArguments, spec.Name)
	}

	result, err := spec.Handler(ctx, execCtx, rawArgs)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("marshal tool %q result: %w", spec.Name, err)
	}
	return truncateRunes(string(encoded), MaxToolResultRunes), nil
}
