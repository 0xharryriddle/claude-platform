// Package session holds the session configuration shared by agentd (which
// stores it) and egress (which enforces its allowlist).
package session

// Config is what a client chose when it created the session.
type Config struct {
	System       string   `json:"system"`
	Tools        []string `json:"tools"`
	Integrations []string `json:"integrations"`
	// Allow lists outbound requests as "METHOD host/path" patterns.
	Allow []string `json:"allow"`
}
