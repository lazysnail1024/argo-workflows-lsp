package workspace

import (
	"context"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
)

// Deprecation describes a deprecated configuration field or schema revision.
type Deprecation struct {
	Code         string `json:"code"`
	Field        string `json:"field"`
	DeprecatedIn string `json:"deprecatedIn"`
	Message      string `json:"message"`
	Replacement  string `json:"replacement"`
}

func evaluateDeprecations(ctx context.Context, cfg Config, explicitSchemaVersion bool) []Deprecation {
	var out []Deprecation
	if explicitSchemaVersion && cfg.SchemaVersion == 1 {
		out = append(out, Deprecation{
			Code:         "CONFIG_SCHEMA_V1_DEPRECATED",
			Field:        "schemaVersion",
			DeprecatedIn: "schemaVersion 2",
			Message:      "configuration schemaVersion 1 is legacy and does not support renderProfiles; migrate to schemaVersion 2.",
			Replacement:  "schemaVersion: 2",
		})
	}
	if len(out) > 0 {
		logger := applog.FromContext(ctx)
		for _, dep := range out {
			logger.Warn("deprecated configuration option", "code", dep.Code, "field", dep.Field, "replacement", dep.Replacement)
		}
	}
	return out
}
