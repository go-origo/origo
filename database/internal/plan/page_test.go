package plan

import (
	"reflect"
	"testing"
	"time"
)

var (
	cursorCols  = []string{"created_at", "title", "id"}
	cursorDesc  = []bool{true, false, false}
	cursorTypes = []reflect.Type{reflect.TypeFor[time.Time](), reflect.TypeFor[string](), reflect.TypeFor[int64]()}
)

func TestCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 123456000, time.UTC)
	tok, err := EncodeCursor(cursorCols, cursorDesc, []reflect.Value{reflect.ValueOf(at), reflect.ValueOf("a,b:c"), reflect.ValueOf(int64(-7))})
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeCursor(tok, cursorCols, cursorDesc, cursorTypes)
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].(time.Time).Equal(at) || got[1] != "a,b:c" || got[2] != int64(-7) {
		t.Fatalf("got %#v", got)
	}
	if _, err := DecodeCursor(tok, cursorCols, []bool{false, false, false}, cursorTypes); err == nil {
		t.Fatal("order mismatch accepted")
	}
}

// FuzzDecodeCursor checks that any token either decodes to values of the
// declared types or fails, without panicking.
func FuzzDecodeCursor(f *testing.F) {
	tok, _ := EncodeCursor(cursorCols, cursorDesc, []reflect.Value{
		reflect.ValueOf(time.Unix(0, 0).UTC()), reflect.ValueOf("x"), reflect.ValueOf(int64(1))})
	f.Add(tok)
	f.Add("")
	f.Add("eyJ2IjoxfQ")
	f.Fuzz(func(t *testing.T, s string) {
		vals, err := DecodeCursor(s, cursorCols, cursorDesc, cursorTypes)
		if err != nil {
			return
		}
		if len(vals) != len(cursorTypes) {
			t.Fatalf("%d values", len(vals))
		}
		for i, v := range vals {
			if reflect.TypeOf(v) != cursorTypes[i] {
				t.Fatalf("value %d is %T", i, v)
			}
		}
	})
}
