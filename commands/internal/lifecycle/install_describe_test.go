package lifecycle

import (
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

// TestDescribeStringsOrBool covers the --dry-run preview rendering for the
// optional hooks/mcp declaration, now that both are name-selection lists
// (D12/D13).
//
// Four realities must stay distinguishable, because a user reviewing
// `da install --generate --dry-run` decides from this line alone: an absent
// key (answer comes from the layer stack), a real selection list, a declared
// but empty list (a declaration that contributes nothing — D12 defines it as
// equivalent to absent), and the retired bool form (round-tripped but no
// longer consumed). Collapsing any pair would be a lie: the retired `false`
// in particular reads as a mask and is not one any more.
func TestDescribeStringsOrBool(t *testing.T) {
	const absent = "(absent — inherited from config layers)"

	tests := []struct {
		name string
		in   *config.StringsOrBool
		want string
	}{
		{name: "nil is absent, not false", in: nil, want: absent},
		{
			name: "retired false is not a mask",
			in:   &config.StringsOrBool{},
			want: "false (retired bool form — ignored, resolves as absent)",
		},
		{
			name: "retired true",
			in:   &config.StringsOrBool{All: true},
			want: "true (retired bool form — ignored, resolves as absent)",
		},
		{
			name: "declared empty list is not the retired false",
			in:   &config.StringsOrBool{Names: []string{}},
			want: "[] (empty selection list — equivalent to absent)",
		},
		{
			name: "selection list of bundle names",
			in:   &config.StringsOrBool{Names: []string{"isp-gate", "pre-compact-gate"}},
			want: "[isp-gate pre-compact-gate] (selection list)",
		},
		{
			name: "selection tokens are shown verbatim",
			in:   &config.StringsOrBool{Names: []string{"!*", "isp-gate", "!noisy"}},
			want: "[!* isp-gate !noisy] (selection list)",
		},
		{
			name: "declared list wins over a stale All",
			in:   &config.StringsOrBool{All: true, Names: []string{"isp-gate"}},
			want: "[isp-gate] (selection list)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertDescribeStringsOrBool(t, tc.in, tc.want) })
	}
}

// assertDescribeStringsOrBool keeps the table's t.Run closures one line long.
func assertDescribeStringsOrBool(t *testing.T, in *config.StringsOrBool, want string) {
	t.Helper()
	if got := describeStringsOrBool(in); got != want {
		t.Errorf("describeStringsOrBool(%+v) = %q, want %q", in, got, want)
	}
}

// TestDescribeOptionalBool covers the bool analog: absent must be rendered
// distinctly from an explicit false.
func TestDescribeOptionalBool(t *testing.T) {
	const absent = "(absent — inherited from config layers)"
	tr, fa := true, false

	tests := []struct {
		name string
		in   *bool
		want string
	}{
		{name: "nil is absent, not false", in: nil, want: absent},
		{name: "explicit false", in: &fa, want: "false"},
		{name: "explicit true", in: &tr, want: "true"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := describeOptionalBool(tc.in); got != tc.want {
				t.Errorf("describeOptionalBool(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
