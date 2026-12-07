package ddns

import (
	"errors"
	"testing"
)

func TestTheThreeModesAreDistinct(t *testing.T) {
	got, err := Decide(ModeDisabled, []string{"example.test"}, "host.example.test")
	if err != nil || got.A || got.PTR || got.Owner != "none" {
		t.Fatalf("disabled = %+v, %v; want no updates", got, err)
	}
	got, err = Decide(ModeServer, []string{"example.test"}, "")
	if err != nil || !got.A || !got.PTR || got.Owner != "server" {
		t.Fatalf("server = %+v, %v; want both records owned by the server", got, err)
	}
	got, err = Decide(ModeNegotiated, []string{"example.test"}, "host.example.test")
	if err != nil || !got.A || !got.PTR || got.Owner != "client" {
		t.Fatalf("negotiated = %+v, %v", got, err)
	}
	if _, err := ParseMode("bogus"); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("ParseMode(bogus) = %v, want ErrInvalidMode", err)
	}
}

// A client cannot write into a zone by naming it in its FQDN option. The
// suffix must be approved and matched on a label boundary.
func TestNegotiatedFQDNMustBeInsideAnApprovedSuffix(t *testing.T) {
	for _, tc := range []struct {
		name string
		fqdn string
		want error
	}{
		{"exact suffix", "example.test", nil},
		{"inside suffix", "host.sub.example.test", nil},
		{"suffix lookalike", "host.notexample.test", ErrSuffixDenied},
		{"unrelated suffix", "host.example.org", ErrSuffixDenied},
		{"single label", "host", ErrInvalidFQDN},
		{"empty label", "host..example.test", ErrInvalidFQDN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decide(ModeNegotiated, []string{"example.test"}, tc.fqdn)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// Negotiated mode without an approved suffix cannot decide anything, so it
// refuses the configuration rather than defaulting to a zone.
func TestNegotiatedNeedsAnApprovedSuffix(t *testing.T) {
	if _, err := Decide(ModeNegotiated, nil, "host.example.test"); !errors.Is(err, ErrNoSuffix) {
		t.Fatalf("err = %v, want ErrNoSuffix", err)
	}
}

// A disabled scope must not publish a record even when the client supplied an
// FQDN and an approved suffix exists.
func TestDisabledNeverPublishes(t *testing.T) {
	got, err := Decide(ModeDisabled, []string{"example.test"}, "host.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if got.A || got.PTR {
		t.Fatal("disabled mode published a record")
	}
}
