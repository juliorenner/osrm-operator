package serving

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// servingSchemaOfGeneratedCRD returns the schema at spec.serving.<path> in the
// generated OSRMDeployment CRD.
func servingSchemaOfGeneratedCRD(t *testing.T, path ...string) schemaNode {
	t.Helper()
	raw, err := os.ReadFile("../../config/crd/bases/osrm.juliorenner_osrmdeployments.yaml")
	if err != nil {
		t.Fatalf("reading the generated CRD: %v", err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema schemaNode `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("parsing the generated CRD: %v", err)
	}
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("CRD has %d versions, want 1", len(crd.Spec.Versions))
	}
	node := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["serving"]
	for _, field := range path {
		node = node.Properties[field]
	}
	return node
}

// schemaNode is the part of an OpenAPI schema the rule lookup walks.
type schemaNode struct {
	Properties  map[string]schemaNode `json:"properties"`
	Items       *schemaNode           `json:"items"`
	Validations []struct {
		Rule string `json:"rule"`
	} `json:"x-kubernetes-validations"`
}
