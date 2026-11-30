package reconcile

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// update regenerates each golden case's expected verdict from the current implementation. The
// regenerated verdicts are only as good as the review they get: diff them, and read every change
// against the input before committing it.
var update = flag.Bool("update", false, "rewrite golden expectations from the current output")

// goldenCase is one file in testdata/golden: real provider episodes, trimmed to the stretch that
// shows a behaviour, and the verdict a person reviewed.
type goldenCase struct {
	Comment string `json:"comment"`
	Source  string `json:"source"`
	Input   Input  `json:"input"`
	Expect  *struct {
		Groups []string `json:"groups"`
		Ratio  string   `json:"ratio"`
	} `json:"expect"`
}

// verdict renders a result as one line per group, by provider and id, which is what a reviewer
// checks and what a diff shows.
func verdict(r Result) ([]string, string) {
	member := func(m Ref) string { return m.Provider + ":" + m.Episode.ProviderID }
	var lines []string
	for _, g := range r.Matches {
		lines = append(lines, "MATCH "+joinRefs(g.Members, member))
	}
	for _, g := range r.Conflicts {
		kind := "CONFLICT "
		if g.Real {
			kind = "CONFLICT* "
		}
		lines = append(lines, kind+joinRefs(g.Members, member))
	}
	for _, u := range r.Unmatched {
		lines = append(lines, "UNMATCHED "+member(u))
	}
	return lines, fmt.Sprintf("%.3f", r.Ratio)
}

func joinRefs(refs []Ref, f func(Ref) string) string {
	parts := make([]string, len(refs))
	for i, r := range refs {
		parts[i] = f(r)
	}
	return strings.Join(parts, " ")
}

func TestGolden(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "golden", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden cases found: %v", err)
	}
	for _, path := range files {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var c goldenCase
			if err := json.Unmarshal(body, &c); err != nil {
				t.Fatal(err)
			}
			if c.Comment == "" {
				t.Error("every case needs a comment saying what it covers")
			}
			groups, ratio := verdict(Reconcile(c.Input))

			if *update {
				c.Expect = &struct {
					Groups []string `json:"groups"`
					Ratio  string   `json:"ratio"`
				}{groups, ratio}
				if err := os.WriteFile(path, formatGolden(c), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			if c.Expect == nil {
				t.Fatal("no expected verdict; run with -update and review the result")
			}
			if !slices.Equal(groups, c.Expect.Groups) || ratio != c.Expect.Ratio {
				t.Errorf("verdict changed\ngot:\n  %s\n  ratio %s\nwant:\n  %s\n  ratio %s",
					strings.Join(groups, "\n  "), ratio, strings.Join(c.Expect.Groups, "\n  "), c.Expect.Ratio)
			}
		})
	}
}

// formatGolden writes a case with one episode and one verdict line per line of the file, so a
// case reads as a table and a changed verdict shows as a changed line.
func formatGolden(c goldenCase) []byte {
	var b bytes.Buffer
	str := func(v any) string { out, _ := json.Marshal(v); return string(out) }
	fmt.Fprintf(&b, "{\n  \"comment\": %s,\n  \"source\": %s,\n  \"input\": {\n", str(c.Comment), str(c.Source))
	fmt.Fprintf(&b, "    \"preferred\": %s,\n    \"providers\": %s,\n    \"episodes\": {\n", str(c.Input.Preferred), str(c.Input.Providers))
	for i, p := range c.Input.Providers {
		fmt.Fprintf(&b, "      %s: [\n", str(p))
		eps := c.Input.Episodes[p]
		for j, e := range eps {
			fmt.Fprintf(&b, "        %s%s\n", str(e), map[bool]string{true: ",", false: ""}[j < len(eps)-1])
		}
		fmt.Fprintf(&b, "      ]%s\n", map[bool]string{true: ",", false: ""}[i < len(c.Input.Providers)-1])
	}
	b.WriteString("    }\n  },\n  \"expect\": {\n    \"groups\": [\n")
	for i, g := range c.Expect.Groups {
		fmt.Fprintf(&b, "      %s%s\n", str(g), map[bool]string{true: ",", false: ""}[i < len(c.Expect.Groups)-1])
	}
	fmt.Fprintf(&b, "    ],\n    \"ratio\": %s\n  }\n}\n", str(c.Expect.Ratio))
	return b.Bytes()
}
