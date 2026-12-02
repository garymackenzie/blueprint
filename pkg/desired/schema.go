package desired

import (
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

// Schema is the JSON Schema (draft 2020-12) of a desired-state document,
// generated from the Go types plus the enums they can't express
// (ADR-0021). It is committed as schemas/desired/v1alpha1.schema.json, and
// a test fails when that file is stale. Editors use it for completion;
// Parse and Validate remain the checks that count, with positions.
func Schema() ([]byte, error) {
	s, err := jsonschema.For[Doc](nil)
	if err != nil {
		return nil, fmt.Errorf("inferring the schema: %w", err)
	}
	s.Schema = "https://json-schema.org/draft/2020-12/schema"
	s.Title = "Blueprint desired state " + APIVersion
	s.Description = "One scope of a fleet's desired state (Global, Group, Site or Cluster); see ADR-0020 and ADR-0021."
	var api any = APIVersion
	at(s, "apiVersion").Const = &api
	enum(at(s, "kind"), string(KindGlobal), string(KindGroup), string(KindSite), string(KindCluster))
	enum(at(s, "selector", "matchExpressions", "[]", "operator"), string(OpIn), string(OpNotIn), string(OpExists), string(OpDoesNotExist))
	enum(at(s, "firmware", "*", "components", "*", "class"), FirmwareClasses...)
	enum(at(s, "os", "packages", "*", "ensure"), string(EnsurePresent), string(EnsureAbsent))
	enum(at(s, "kubernetes", "distribution"), Distributions...)
	enum(at(s, "cni", "type"), CNITypes...)
	enum(at(s, "invariants", "*", "severity"), Severities...)
	labels := at(s, "labels")
	labels.Properties = map[string]*jsonschema.Schema{
		LabelApproval:          {Type: "string"},
		LabelMaintenanceWindow: {Type: "string", Description: `e.g. "sat,sun 01:00-05:00 Europe/Berlin"; several separated by ";"`},
	}
	enum(labels.Properties[LabelApproval], ApprovalLevels...)
	return json.MarshalIndent(s, "", "  ")
}

// at walks a schema: a property name, "*" for a map's values or "[]" for
// a list's items.
func at(s *jsonschema.Schema, path ...string) *jsonschema.Schema {
	for _, seg := range path {
		switch seg {
		case "*":
			s = s.AdditionalProperties
		case "[]":
			s = s.Items
		default:
			s = s.Properties[seg]
		}
	}
	return s
}

func enum(s *jsonschema.Schema, values ...string) {
	s.Enum = make([]any, len(values))
	for i, v := range values {
		s.Enum[i] = v
	}
}
