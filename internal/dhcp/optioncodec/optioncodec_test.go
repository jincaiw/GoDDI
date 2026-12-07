package optioncodec

import (
	"errors"
	"testing"
)

func v4(code int, value, priority string) Entry {
	level, err := ParseLevel(priority)
	if err != nil {
		panic(err)
	}
	return Entry{Family: Family4, Code: code, Value: value, Level: level, Target: "scope-1"}
}

func TestIllegalCodesLengthsAndReservedFieldsAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   Entry
		want error
	}{
		{"zero code", v4(0, "192.0.2.1", "scope"), ErrInvalidCode},
		{"v4 code above 254", v4(255, "192.0.2.1", "scope"), ErrInvalidCode},
		{"unknown v4 code", v4(77, "value", "scope"), ErrInvalidCode},
		{"reserved lease time", v4(51, "3600", "scope"), ErrReserved},
		{"reserved server id", v4(54, "192.0.2.1", "scope"), ErrReserved},
		{"reserved T1", v4(58, "1800", "scope"), ErrReserved},
		{"reserved T2", v4(59, "3150", "scope"), ErrReserved},
		{"v4 address in v6 list", Entry{Family: Family6, Code: 23, Value: "192.0.2.53", Level: LevelScope, Target: "s"}, ErrFamilyMismatch},
		{"v6 address in v4 list", v4(6, "2001:db8::53", "scope"), ErrFamilyMismatch},
		{"value too long for v4", v4(12, string(make([]byte, 256)), "scope"), ErrInvalidLength},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// The same code at the same level and target is a conflict, regardless of row
// order. It must not be silently overwritten.
func TestADuplicateAtOneLevelIsRefused(t *testing.T) {
	entries := []Entry{
		v4(6, "192.0.2.1", "scope"),
		v4(6, "192.0.2.2", "scope"),
	}
	if err := ValidateAll(entries); !errors.Is(err, ErrDuplicateLevel) {
		t.Fatalf("err = %v, want ErrDuplicateLevel", err)
	}
	// A code at different levels is the normal priority ladder, not a conflict.
	ok := []Entry{v4(6, "192.0.2.1", "global"), v4(6, "192.0.2.2", "scope")}
	if err := ValidateAll(ok); err != nil {
		t.Fatalf("distinct levels must be legal: %v", err)
	}
}

// Reservation > client_class > scope > global, independent of input order.
func TestPriorityIsDeterministic(t *testing.T) {
	entries := []Entry{
		v4(6, "192.0.2.4", "global"),
		v4(6, "192.0.2.3", "scope"),
		v4(6, "192.0.2.2", "client_class"),
		v4(6, "192.0.2.1", "reservation"),
	}
	for i := 0; i < 4; i++ {
		got, err := Resolve(entries)
		if err != nil {
			t.Fatal(err)
		}
		if got[6] != "192.0.2.1" {
			t.Fatalf("winner = %q, want the reservation value", got[6])
		}
		entries = append(entries[1:], entries[0])
	}
	withoutReservation, err := Resolve([]Entry{
		v4(6, "192.0.2.4", "global"),
		v4(6, "192.0.2.3", "scope"),
		v4(6, "192.0.2.2", "client_class"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if withoutReservation[6] != "192.0.2.2" {
		t.Fatalf("winner = %q, want the client_class value", withoutReservation[6])
	}
}

// A v4 option's length is one octet and a v6 option's is two. WireLength is
// what the encoder must fit; an oversized value is refused before encoding.
func TestWireLengthsFitTheirFields(t *testing.T) {
	got, err := WireLength(v4(6, "192.0.2.1,192.0.2.2", "scope"))
	if err != nil || got != 8 {
		t.Fatalf("v4 DNS length = %d, %v; want 8", got, err)
	}
	got, err = WireLength(Entry{Family: Family6, Code: 23,
		Value: "2001:db8::1,2001:db8::2", Level: LevelScope, Target: "s"})
	if err != nil || got != 32 {
		t.Fatalf("v6 DNS length = %d, %v; want 32", got, err)
	}
	if _, err := WireLength(v4(12, string(make([]byte, 256)), "scope")); !errors.Is(err, ErrInvalidLength) {
		t.Fatalf("oversized value err = %v, want ErrInvalidLength", err)
	}
}

// Mixed family is refused by code identity as well as by address type.
func TestAFamilyIsNotInferredFromTheCodeAlone(t *testing.T) {
	if err := Validate(Entry{Family: Family6, Code: 51, Value: "3600", Level: LevelScope, Target: "s"}); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("v6 code 51 was accepted: %v", err)
	}
	if err := Validate(v4(23, "2001:db8::53", "scope")); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("v4 code 23 was accepted: %v", err)
	}
}
