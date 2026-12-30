package beesuh

import (
	"errors"
	"slices"
	"sort"

	"github.com/mrchypark/beesuh/model"
)

// AgentProfile defines a versioned, named agent configuration backed by an
// optional immutable ArtifactRef bundle.
type AgentProfile struct {
	AgentID        string            `json:"agent_id"`
	Version        string            `json:"version,omitempty"`
	BundleRef      *ArtifactRef      `json:"bundle_ref,omitempty"`
	System         string            `json:"system,omitempty"`
	SkillsDir      string            `json:"skills_dir,omitempty"`
	Memory         bool              `json:"memory,omitempty"`
	AllowedTools   []string          `json:"allowed_tools,omitempty"`
	CompatibleFrom []string          `json:"compatible_from,omitempty"`
	DefaultTier    string            `json:"default_tier,omitempty"`
	ModelTiers     map[string]string `json:"model_tiers,omitempty"`
}

// Validate checks bounds and immutability invariants on an AgentProfile.
func (p AgentProfile) Validate() error {
	if !validSkillName(p.AgentID) {
		return errors.New("beesuh: agent profile requires a valid agent_id")
	}
	if len(p.Version) > 64 {
		return errors.New("beesuh: agent profile version is too long")
	}
	if p.BundleRef != nil {
		if err := p.BundleRef.Validate(); err != nil {
			return err
		}
	}
	if len(p.System) > 16<<10 {
		return errors.New("beesuh: agent profile system prompt exceeds 16 KiB")
	}
	if !validModelTier(p.DefaultTier) {
		return errors.New("beesuh: agent profile default_tier must be empty, light, or deep")
	}
	for tier, prov := range p.ModelTiers {
		if tier == "" || !validModelTier(tier) || !model.ValidProviderID(prov) {
			return errors.New("beesuh: invalid agent profile model_tiers entry")
		}
	}
	return nil
}

type compiledAgentProfile struct {
	spec           AgentProfile
	skills         map[string]string
	allowedTools   map[string]bool
	compatibleFrom map[string]bool
	profileDigest  string
}

func (n *nativeEngine) compileAgentProfile(p AgentProfile) (*compiledAgentProfile, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	for tier, prov := range p.ModelTiers {
		if _, ok := n.clients[prov]; !ok {
			return nil, errors.New("beesuh: agent profile model_tiers references unconfigured provider for tier " + tier)
		}
	}
	skills := map[string]string{}
	if p.SkillsDir != "" {
		if err := loadSkillsDir(p.SkillsDir, skills); err != nil {
			return nil, err
		}
	}
	var allowed map[string]bool
	if len(p.AllowedTools) > 0 {
		allowed = make(map[string]bool, len(p.AllowedTools))
		for _, name := range p.AllowedTools {
			allowed[name] = true
		}
	}
	compat := make(map[string]bool, len(p.CompatibleFrom))
	for _, oldDigest := range p.CompatibleFrom {
		if oldDigest != "" {
			compat[oldDigest] = true
		}
	}
	bundleKey := ""
	if p.BundleRef != nil {
		bundleKey = p.BundleRef.CacheKey()
	}
	sortedAllowed := slices.Clone(p.AllowedTools)
	sort.Strings(sortedAllowed)
	profileDigest := digest(map[string]any{
		"agent_id":      p.AgentID,
		"bundle_ref":    bundleKey,
		"system":        p.System,
		"memory":        p.Memory,
		"skills":        skills,
		"allowed_tools": sortedAllowed,
	})
	return &compiledAgentProfile{
		spec:           p,
		skills:         skills,
		allowedTools:   allowed,
		compatibleFrom: compat,
		profileDigest:  profileDigest,
	}, nil
}

// RegisterAgentProfile dynamically registers or updates a named AgentProfile on
// a running Runtime (e.g., when promoting a new immutable bundle version).
func (r *Runtime) RegisterAgentProfile(p AgentProfile) (string, error) {
	if r.native == nil {
		return "", errors.New("beesuh: agent profiles require the native backend")
	}
	compiled, err := r.native.compileAgentProfile(p)
	if err != nil {
		return "", err
	}
	r.native.profileMu.Lock()
	r.native.agentProfiles[p.AgentID] = compiled
	r.native.profileMu.Unlock()
	return compiled.profileDigest, nil
}

// AgentProfileSummary describes an active registered AgentProfile without
// exposing raw skill contents or secrets.
type AgentProfileSummary struct {
	AgentID       string            `json:"agent_id"`
	Version       string            `json:"version,omitempty"`
	ProfileDigest string            `json:"profile_digest"`
	BundleRef     *ArtifactRef      `json:"bundle_ref,omitempty"`
	Memory        bool              `json:"memory,omitempty"`
	AllowedTools  []string          `json:"allowed_tools,omitempty"`
	DefaultTier   string            `json:"default_tier,omitempty"`
	ModelTiers    map[string]string `json:"model_tiers,omitempty"`
}

// ListAgentProfiles returns all registered AgentProfiles in sorted order.
func (r *Runtime) ListAgentProfiles() []AgentProfileSummary {
	if r.native == nil {
		return nil
	}
	r.native.profileMu.RLock()
	ids := make([]string, 0, len(r.native.agentProfiles))
	for id := range r.native.agentProfiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]AgentProfileSummary, 0, len(ids))
	for _, id := range ids {
		p := r.native.agentProfiles[id]
		var tiers map[string]string
		if len(p.spec.ModelTiers) > 0 {
			tiers = make(map[string]string, len(p.spec.ModelTiers))
			for k, v := range p.spec.ModelTiers {
				tiers[k] = v
			}
		}
		out = append(out, AgentProfileSummary{
			AgentID:       p.spec.AgentID,
			Version:       p.spec.Version,
			ProfileDigest: p.profileDigest,
			BundleRef:     p.spec.BundleRef,
			Memory:        p.spec.Memory,
			AllowedTools:  slices.Clone(p.spec.AllowedTools),
			DefaultTier:   p.spec.DefaultTier,
			ModelTiers:    tiers,
		})
	}
	r.native.profileMu.RUnlock()
	return out
}

func (n *nativeEngine) lookupAgentProfile(agentID string) (*compiledAgentProfile, bool) {
	if agentID == "" {
		return nil, false
	}
	n.profileMu.RLock()
	p, ok := n.agentProfiles[agentID]
	n.profileMu.RUnlock()
	return p, ok
}

func (n *nativeEngine) profileDigestFor(agentID string) (string, error) {
	if agentID == "" {
		return n.profile, nil
	}
	p, ok := n.lookupAgentProfile(agentID)
	if !ok {
		return "", ErrNotFound
	}
	return p.profileDigest, nil
}

func (n *nativeEngine) profileCompatible(agentID, existing, target string) bool {
	if existing == target {
		return true
	}
	p, ok := n.lookupAgentProfile(agentID)
	if !ok {
		return false
	}
	return p.compatibleFrom[existing]
}

func (n *nativeEngine) toolsFor(agentID string) []model.Tool {
	p, ok := n.lookupAgentProfile(agentID)
	if !ok || p.allowedTools == nil {
		return n.tools
	}
	filtered := make([]model.Tool, 0, len(n.tools))
	for _, t := range n.tools {
		if p.allowedTools[t.Function.Name] {
			filtered = append(filtered, t)
		}
	}
	return filtered
}
