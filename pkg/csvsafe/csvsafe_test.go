package csvsafe

import "testing"

// A cell that begins with a formula character must come back as text, and one
// that cannot be a formula must come back untouched -- an export that quotes
// every value would corrupt the data it is supposed to hand over.
func TestAFormulaCellBecomesTextAndADataCellStaysItself(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"=1+1", "'=1+1"},
		{"+SUM(A1:A2)", "'+SUM(A1:A2)"},
		{"-2+3", "'-2+3"},
		{"@SUM(A1)", "'@SUM(A1)"},
		{"\t=1+1", "'\t=1+1"},
		{"\r=1+1", "'\r=1+1"},
		{"=cmd|'/c calc'!A0", "'=cmd|'/c calc'!A0"},
		// Already inert or plainly data: unchanged.
		{"web-01", "web-01"},
		{"10.0.0.1", "10.0.0.1"},
		{"'=1+1", "'=1+1"},
		{"", ""},
		{"a=b", "a=b"},
		{"=", "'="},
	} {
		if got := Field(tc.in); got != tc.want {
			t.Errorf("Field(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFieldsCoversEveryCell(t *testing.T) {
	got := Fields([]string{"=x", "plain", "-y"})
	want := []string{"'=x", "plain", "'-y"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Fields()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// The escape has to be reversible, or exporting and re-importing changes the
// data it was supposed to preserve.
func TestTheEscapeRoundTrips(t *testing.T) {
	for _, in := range []string{"@", "=1+1", "+x", "-y", "@SUM(A1)", "web-01", "10.0.0.1", "", "'already"} {
		if got := Unfield(Field(in)); got != in {
			t.Errorf("Unfield(Field(%q)) = %q, want the original", in, got)
		}
	}
	if got := Unfield("plain"); got != "plain" {
		t.Errorf("Unfield(plain) = %q, want unchanged", got)
	}
}
