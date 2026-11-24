package registry

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"go.yaml.in/yaml/v3"

	"istando.dev/internal/validate"
)

// TestExamples writes every entry in examples/examples.yaml, so the
// samples the README points at stay valid.
func TestExamples(t *testing.T) {
	b, err := os.ReadFile("../../examples/examples.yaml")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, true)
	for _, g := range []string{"models", "data"} {
		if err := e.svc.AssignGroup(e.ctx, e.as("heather"), g, GroupOwner{User: "heather"}); err != nil {
			t.Fatal(err)
		}
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	n := 0
	for {
		var doc map[string]any
		if err := d.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		w := Write{Metadata: map[string]any{}}
		for k, v := range doc {
			s, _ := v.(string)
			switch k {
			case "groupId":
				w.GroupID = s
			case "artifactId":
				w.ArtifactID = s
			case "version":
				w.Version = s
			case "kind":
				w.Kind = s
			case "summary":
				w.Summary = s
			case "contentType":
				w.ContentType = s
			case "body":
				w.Body = []byte(s)
			case "tags":
				for _, t := range v.([]any) {
					w.Tags = append(w.Tags, t.(string))
				}
			case "related":
				for _, r := range v.([]any) {
					m := r.(map[string]any)
					w.Related = append(w.Related, validate.Related{Ref: m["ref"].(string), Relation: m["relation"].(string)})
				}
			default:
				w.Metadata[k] = v
			}
		}
		if _, err := e.svc.Create(e.ctx, e.as("heather"), w); err != nil {
			t.Errorf("%s:%s: %v", w.GroupID, w.ArtifactID, err)
		}
		n++
	}
	if n == 0 {
		t.Fatal("no examples")
	}
}
