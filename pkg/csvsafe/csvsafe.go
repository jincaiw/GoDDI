// Package csvsafe neutralises spreadsheet formula injection in CSV exports.
//
// A CSV cell whose text begins with =, +, -, @ or the control characters
// TAB/CR is not data to a spreadsheet: it is an instruction. The exported rows
// carry operator- and client-supplied text -- a hostname, an owner, a
// description, a DNS query name -- so a value such as
// "=HYPERLINK(\"http://attacker\",\"click\")" or "=cmd|'/c calc'!A0" would run
// when the operator opens the download. Every exporter in this repository
// therefore passes its cells through Field before writing.
//
// The defence is the one OWASP recommends for CSV: prefix the cell with a
// single quote so the spreadsheet treats it as text. It is deliberately applied
// to the value, not to the writer, because encoding/csv already quotes fields
// that contain separators and newlines -- the two are independent problems.
package csvsafe

import "strings"

// prefixes are the leading characters a spreadsheet reads as the start of a
// formula. TAB and CR are included because a spreadsheet strips leading
// whitespace before deciding, which makes "\t=1+1" a formula too.
const prefixes = "=+-@\t\r"

// Field returns s unchanged when it cannot be read as a formula, and otherwise
// returns it prefixed with a single quote.
//
// A leading single quote is not itself added twice: a value that already starts
// with one is already inert, so it is left alone rather than becoming "”=x".
func Field(s string) string {
	if s == "" || !strings.ContainsRune(prefixes, rune(s[0])) {
		return s
	}
	if strings.HasPrefix(s, "'") {
		return s
	}
	return "'" + s
}

// Unfield reverses Field for a value this package wrote.
//
// Export escaping has to be symmetric or a round trip changes the data: a DNS
// record owner "@" would come back as "'@" and stop matching its own zone. Only
// the exact form Field produces is unwrapped -- a value that merely starts with
// an apostrophe and a formula character but was written by an operator is
// indistinguishable from an escaped one, so it is unwrapped too; that is the
// price of a reversible escape and it is the same trade every CSV tool makes.
func Unfield(s string) string {
	if len(s) < 2 || s[0] != '\'' {
		return s
	}
	if strings.ContainsRune(prefixes, rune(s[1])) {
		return s[1:]
	}
	return s
}

// Unfields applies Unfield to every element of a row.
func Unfields(row []string) []string {
	out := make([]string, len(row))
	for i, s := range row {
		out[i] = Unfield(s)
	}
	return out
}

// Fields applies Field to every element of a row.
func Fields(row []string) []string {
	out := make([]string, len(row))
	for i, s := range row {
		out[i] = Field(s)
	}
	return out
}
