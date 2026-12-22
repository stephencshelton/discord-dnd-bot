// Package campaignpack defines the declarative, RPG-system-agnostic campaign
// configuration pack schema, strict JSON parser/validator, and bounded integer
// formula evaluator.
//
// Campaign packs let a DM opt into optional features (modules), define
// reusable personas, bind Discord channels, declare named DC/check formulas,
// and override per-kind approval policies — all persisted in campaigns.config
// as JSONB. An empty pack ({}) keeps every optional module disabled and
// defaults approval policies to dm_review.
package campaignpack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// Schema version and structural bounds. These are safety caps on untrusted
// Discord attachment imports, not operational deployment knobs.
const (
	// SupportedVersion is the current campaign pack schema version. Version 0
	// (omitted in "{}") is normalized to SupportedVersion on parse.
	SupportedVersion = 1

	// MaxPackBytes caps raw serialized pack size (64 KiB) so a large uploaded
	// file cannot bloat gateway memory or PostgreSQL JSONB storage.
	MaxPackBytes = 64 * 1024

	// MaxModules caps the number of feature toggle entries in one pack.
	MaxModules = 64

	// MaxPersonas caps the number of persona definitions in one pack.
	MaxPersonas = 16

	// MaxFormulas caps the number of named arithmetic formulas in one pack.
	MaxFormulas = 64

	// MaxApprovalPolicies caps the number of approval-policy overrides.
	MaxApprovalPolicies = 64

	// MaxKeyLen bounds map keys (module names, persona keys, formula names,
	// approval policy kinds) so Discord summaries stay readable.
	MaxKeyLen = 64

	// MaxPersonaNameLen bounds a persona's display name (matches Discord's
	// embed author/title readability range).
	MaxPersonaNameLen = 100

	// MaxPersonaInstructionsLen bounds a persona's system instructions so a
	// single persona cannot crowd out campaign context in downstream prompts.
	MaxPersonaInstructionsLen = 2000

	// MaxPersonaStyleLen bounds the optional short style label on a persona.
	MaxPersonaStyleLen = 200

	// MaxEmbedColor is the maximum valid 24-bit RGB integer for Discord embeds.
	MaxEmbedColor = 0xFFFFFF

	// MaxChannelIDLen bounds Discord snowflake IDs (64-bit unsigned decimal
	// integers are at most 20 digits; 32 leaves margin without allowing prose).
	MaxChannelIDLen = 32
)

// ApprovalMode controls whether a proposed campaign-state or action change
// requires explicit DM approval or may be applied automatically.
type ApprovalMode string

const (
	// ApprovalModeDMReview requires a human DM to approve the proposal before
	// it touches canon. This is the safe default.
	ApprovalModeDMReview ApprovalMode = "dm_review"

	// ApprovalModeAuto allows the configured action/proposal kind to proceed
	// without manual DM review.
	ApprovalModeAuto ApprovalMode = "auto"
)

// ValidApprovalMode reports whether m is a recognized approval mode.
func ValidApprovalMode(m ApprovalMode) bool {
	return m == ApprovalModeDMReview || m == ApprovalModeAuto
}

// Persona describes an optional voice/persona configuration for a campaign
// surface. Any prompt builder that injects Persona.Instructions or
// Persona.Style must still fence untrusted user/transcript inputs separately.
type Persona struct {
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	Style        string `json:"style,omitempty"`
	Color        int    `json:"color,omitempty"`
}

// ChannelBindings holds optional Discord channel IDs bound to specific
// campaign workflows. Empty strings mean unbound.
type ChannelBindings struct {
	BroadcastChannelID string `json:"broadcast_channel_id,omitempty"`
	DowntimeChannelID  string `json:"downtime_channel_id,omitempty"`
	AuditLogChannelID  string `json:"audit_log_channel_id,omitempty"`
}

// Pack is the root declarative configuration stored in campaigns.config.
type Pack struct {
	Version          int                     `json:"version,omitempty"`
	Modules          map[string]bool         `json:"modules,omitempty"`
	Personas         map[string]Persona      `json:"personas,omitempty"`
	Channels         ChannelBindings         `json:"channels,omitempty"`
	Formulas         map[string]string       `json:"formulas,omitempty"`
	ApprovalPolicies map[string]ApprovalMode `json:"approval_policies,omitempty"`
}

// Default returns a valid empty v1 campaign pack.
func Default() *Pack {
	return &Pack{Version: SupportedVersion}
}

// Parse decodes a strict JSON campaign pack, rejecting unknown fields, trailing
// data, oversized payloads, and schema violations. Empty or whitespace-only
// input is treated as an empty v1 pack for backward compatibility with existing
// campaign rows.
func Parse(data []byte) (*Pack, error) {
	if len(data) > MaxPackBytes {
		return nil, fmt.Errorf("campaign pack exceeds max size (%d > %d bytes)", len(data), MaxPackBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return Default(), nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("decode campaign pack: root value must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	var p Pack
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("decode campaign pack: %w", err)
	}
	// Reject trailing tokens (e.g. two concatenated JSON objects).
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("decode campaign pack: unexpected trailing JSON data")
		}
		return nil, fmt.Errorf("decode campaign pack: trailing data: %w", err)
	}

	if p.Version == 0 {
		p.Version = SupportedVersion
	}
	if err := Validate(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Validate checks all schema invariants on p.
func Validate(p *Pack) error {
	if p == nil {
		return errors.New("campaign pack is nil")
	}
	if p.Version != 0 && p.Version != SupportedVersion {
		return fmt.Errorf("unsupported campaign pack version %d (supported: %d)", p.Version, SupportedVersion)
	}

	if len(p.Modules) > MaxModules {
		return fmt.Errorf("too many modules (%d > %d)", len(p.Modules), MaxModules)
	}
	for _, k := range sortedKeys(p.Modules) {
		if err := validateKey("module", k); err != nil {
			return err
		}
	}

	if len(p.Personas) > MaxPersonas {
		return fmt.Errorf("too many personas (%d > %d)", len(p.Personas), MaxPersonas)
	}
	for _, k := range sortedKeys(p.Personas) {
		if err := validateKey("persona", k); err != nil {
			return err
		}
		if err := validatePersona(k, p.Personas[k]); err != nil {
			return err
		}
	}

	if err := validateChannelID("broadcast_channel_id", p.Channels.BroadcastChannelID); err != nil {
		return err
	}
	if err := validateChannelID("downtime_channel_id", p.Channels.DowntimeChannelID); err != nil {
		return err
	}
	if err := validateChannelID("audit_log_channel_id", p.Channels.AuditLogChannelID); err != nil {
		return err
	}

	if len(p.Formulas) > MaxFormulas {
		return fmt.Errorf("too many formulas (%d > %d)", len(p.Formulas), MaxFormulas)
	}
	for _, k := range sortedKeys(p.Formulas) {
		if err := validateKey("formula", k); err != nil {
			return err
		}
		expr := p.Formulas[k]
		if err := ValidateExpression(expr); err != nil {
			return fmt.Errorf("formula %q: %w", k, err)
		}
	}

	if len(p.ApprovalPolicies) > MaxApprovalPolicies {
		return fmt.Errorf("too many approval policies (%d > %d)", len(p.ApprovalPolicies), MaxApprovalPolicies)
	}
	for _, k := range sortedKeys(p.ApprovalPolicies) {
		if err := validateKey("approval policy", k); err != nil {
			return err
		}
		mode := p.ApprovalPolicies[k]
		if !ValidApprovalMode(mode) {
			return fmt.Errorf("approval policy %q: invalid mode %q (want %q or %q)",
				k, mode, ApprovalModeDMReview, ApprovalModeAuto)
		}
	}

	return nil
}

// Marshal validates p and encodes it as canonical JSON suitable for storage in
// campaigns.config.
func (p *Pack) Marshal() (json.RawMessage, error) {
	if p == nil {
		p = Default()
	}
	cp := *p
	if cp.Version == 0 {
		cp.Version = SupportedVersion
	}
	if err := Validate(&cp); err != nil {
		return nil, err
	}
	data, err := json.Marshal(&cp)
	if err != nil {
		return nil, fmt.Errorf("marshal campaign pack: %w", err)
	}
	if len(data) > MaxPackBytes {
		return nil, fmt.Errorf("campaign pack exceeds max size (%d > %d bytes)", len(data), MaxPackBytes)
	}
	return json.RawMessage(data), nil
}

// ModuleEnabled reports whether the named optional module is enabled. Unset
// modules and nil packs always return false.
func (p *Pack) ModuleEnabled(name string) bool {
	if p == nil || p.Modules == nil {
		return false
	}
	return p.Modules[name]
}

// ApprovalModeFor returns the configured approval mode for kind, falling back
// to defaultMode when unset, and to ApprovalModeDMReview if defaultMode is
// empty or invalid.
func (p *Pack) ApprovalModeFor(kind string, defaultMode ApprovalMode) ApprovalMode {
	if p != nil && p.ApprovalPolicies != nil {
		if mode, ok := p.ApprovalPolicies[kind]; ok && ValidApprovalMode(mode) {
			return mode
		}
	}
	if ValidApprovalMode(defaultMode) {
		return defaultMode
	}
	return ApprovalModeDMReview
}

// EvalFormula evaluates a named formula from the pack using vars.
func (p *Pack) EvalFormula(name string, vars map[string]int) (int, error) {
	if p == nil || p.Formulas == nil {
		return 0, fmt.Errorf("formula %q not found", name)
	}
	expr, ok := p.Formulas[name]
	if !ok {
		return 0, fmt.Errorf("formula %q not found", name)
	}
	return EvalExpression(expr, vars)
}

func validateKey(kind, key string) error {
	if key == "" {
		return fmt.Errorf("%s key must not be empty", kind)
	}
	if len(key) > MaxKeyLen {
		return fmt.Errorf("%s key %q exceeds max length (%d > %d)", kind, key, len(key), MaxKeyLen)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '_' || c == '-' || c == '.'
		if !isAlpha && !isDigit && !isPunct {
			return fmt.Errorf("%s key %q contains invalid character %q (allowed: a-z, A-Z, 0-9, _, -, .)", kind, key, c)
		}
	}
	return nil
}

func validatePersona(key string, p Persona) error {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return fmt.Errorf("persona %q: name must not be empty", key)
	}
	if n := utf8.RuneCountInString(p.Name); n > MaxPersonaNameLen {
		return fmt.Errorf("persona %q: name exceeds max length (%d > %d)", key, n, MaxPersonaNameLen)
	}
	instructions := strings.TrimSpace(p.Instructions)
	if instructions == "" {
		return fmt.Errorf("persona %q: instructions must not be empty", key)
	}
	if n := utf8.RuneCountInString(p.Instructions); n > MaxPersonaInstructionsLen {
		return fmt.Errorf("persona %q: instructions exceed max length (%d > %d)", key, n, MaxPersonaInstructionsLen)
	}
	if n := utf8.RuneCountInString(p.Style); n > MaxPersonaStyleLen {
		return fmt.Errorf("persona %q: style exceeds max length (%d > %d)", key, n, MaxPersonaStyleLen)
	}
	if p.Color < 0 || p.Color > MaxEmbedColor {
		return fmt.Errorf("persona %q: color %d out of range [0, %d]", key, p.Color, MaxEmbedColor)
	}
	return nil
}

func validateChannelID(field, id string) error {
	if id == "" {
		return nil
	}
	if len(id) > MaxChannelIDLen {
		return fmt.Errorf("channels.%s exceeds max length (%d > %d)", field, len(id), MaxChannelIDLen)
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return fmt.Errorf("channels.%s %q must be a numeric Discord snowflake ID", field, id)
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
