package config

import "strings"

// BaselinePolicy disables the context-engineering levers. It is the control
// arm for experiments: no layered session knowledge, no compression, no
// deduplication, no exploration budget and no verification gate.
func BaselinePolicy() PolicyConfig {
	return PolicyConfig{
		Name:               "baseline",
		LayeredContext:     false,
		Compression:        false,
		DedupeObservations: false,
		ExplorationBudget:  0,
		VerificationGate:   false,
		SearchResultLimit:  40,
		MaxOutputChars:     12000,
		WarnRepeatedCalls:  false,
	}
}

// OptimizedPolicy enables layered context, compression, deduplication, an
// exploration budget and the verification gate.
func OptimizedPolicy() PolicyConfig {
	return PolicyConfig{
		Name:               "optimized",
		LayeredContext:     true,
		Compression:        true,
		DedupeObservations: true,
		ExplorationBudget:  10,
		VerificationGate:   true,
		SearchResultLimit:  40,
		MaxOutputChars:     12000,
		WarnRepeatedCalls:  true,
	}
}

// ApplyPolicyName switches the policy preset. It returns false for an unknown
// name, leaving the configuration unchanged.
func (c *Config) ApplyPolicyName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "default":
		return true
	case "baseline", "control":
		c.Policy = BaselinePolicy()
		return true
	case "optimized", "opt":
		c.Policy = OptimizedPolicy()
		return true
	}
	return false
}
