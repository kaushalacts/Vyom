package correlate

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRuleYAMLRoundTrip(t *testing.T) {
	in := LearnedMapping{Host: "img.example.com", Storage: "prv_1", StripPrefix: "/media", AddPrefix: "x/"}.Rule()
	b, err := yaml.Marshal(Config{Rules: []Rule{in}})
	if err != nil {
		t.Fatal(err)
	}
	var out Config
	if err := yaml.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Rules) != 1 || out.Rules[0].PathPrefix != "/media" || out.Rules[0].KeyPrefix != "x/" || out.Rules[0].Hosts[0] != "img.example.com" {
		t.Fatalf("round trip = %+v\n%s", out.Rules, b)
	}
	if err := out.Validate(); err != nil {
		t.Fatalf("pasted rule invalid: %v", err)
	}
}
