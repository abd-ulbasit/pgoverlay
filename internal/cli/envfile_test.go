package cli

import (
	"maps"
	"strings"
	"testing"
)

func TestParseEnvFile(t *testing.T) {
	in := "# comment\n\n   \n  # indented\nA=1\r\nB= two = three  \nC=\n_d9=\"half\nE='x' y\nF=a#b"
	want := map[string]string{"A": "1", "B": " two = three  ", "C": "", "_d9": `"half`, "E": "'x' y", "F": "a#b"}
	got, err := parseEnvFile(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Every value below is a secret: the error says where and why, never what.
func TestParseEnvFileErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []string
	}{
		"no equals":     {"A=1\nhunter2\n", []string{"line 2", "no ="}},
		"bad name":      {"hunter2-key=1", []string{"line 1", "name"}},
		"leading space": {" A=hunter2", []string{"line 1", "name"}},
		"export":        {"export A=hunter2", []string{"line 1", "export"}},
		"twice":         {"A=1\n# c\nA=hunter2", []string{"line 3", "line 1"}},
		"double quoted": {`A="hunter2"`, []string{"line 1", "quote"}},
		"single quoted": {"A='hunter2'", []string{"line 1", "quote"}},
		"empty quotes":  {`A=""`, []string{"line 1", "quote"}},
		"no variables":  {"# nothing\n\n", []string{"no variables"}},
		"line too long": {"A=hunter2" + strings.Repeat("x", maxEnvLine), []string{"line 1", "longer"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseEnvFile(strings.NewReader(tc.in))
			wantErr(t, err, tc.want...)
			if got != nil || strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}
