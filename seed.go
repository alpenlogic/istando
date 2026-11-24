// Package istando embeds the registry seed: the reserved kinds and relations,
// and the envelope schema every entry is validated against.
package istando

import "embed"

//go:embed seed/envelope.yaml seed/registry.kind/*.yaml seed/registry.relation/*.yaml
var SeedFS embed.FS
