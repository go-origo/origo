package core

import (
	"context"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func TestCrossFieldValidation(t *testing.T) {
	type embeddedBounds struct {
		Min int `json:"min"`
	}
	type pair struct {
		Code int `json:"code"`
	}
	type nestedRange struct {
		embeddedBounds
		Max   int       `json:"max" validate:"gtefield=Min"`
		Start time.Time `json:"start"`
		End   time.Time `json:"end" validate:"gtfield=Start"`
	}
	type input struct {
		embeddedBounds
		Password    string        `json:"password"`
		Confirm     string        `json:"confirm" validate:"eqfield=Password"`
		OldPass     string        `json:"old_pass"`
		NewPass     string        `json:"new_pass" validate:"nefield=OldPass"`
		Max         int           `json:"max" validate:"gtfield=Min"`
		Low         uint          `json:"low"`
		High        uint          `json:"high" validate:"gtefield=Low"`
		Ceiling     float64       `json:"ceiling"`
		Floor       float64       `json:"floor" validate:"ltfield=Ceiling"`
		MaxDur      time.Duration `json:"max_dur"`
		CurDur      time.Duration `json:"cur_dur" validate:"ltefield=MaxDur"`
		StartAt     time.Time     `json:"start_at"`
		SameInstant time.Time     `json:"same_instant" validate:"eqfield=StartAt"`
		FlagA       bool          `json:"flag_a"`
		FlagB       bool          `json:"flag_b" validate:"nefield=FlagA"`
		PairA       pair          `json:"pair_a"`
		PairB       pair          `json:"pair_b" validate:"eqfield=PairA"`
		OptRef      *string       `json:"opt_ref"`
		OptVal      *string       `json:"opt_val" validate:"eqfield=OptRef"`
		DoublePtr   **int         `json:"double_ptr" validate:"gtfield=Min"`
		OptEnd      *time.Time    `json:"opt_end" validate:"omitempty,gtfield=StartAt"`
		Ranges      []nestedRange `json:"ranges"`
	}

	app := New(channel.Key{}, App{})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)

	utc := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	plusTwo := utc.In(time.FixedZone("UTC+2", 2*3600))
	later := utc.Add(time.Hour)
	var nilInt *int
	four := 4
	pFour := &four
	s1, s2 := "abc", "xyz"

	valid := input{
		embeddedBounds: embeddedBounds{Min: 5},
		Password:       "secret",
		Confirm:        "secret",
		OldPass:        "old",
		NewPass:        "new",
		Max:            10,
		Low:            3,
		High:           3,
		Ceiling:        10.5,
		Floor:          9.5,
		MaxDur:         5 * time.Second,
		CurDur:         5 * time.Second,
		StartAt:        utc,
		SameInstant:    plusTwo,
		FlagA:          false,
		FlagB:          true,
		PairA:          pair{Code: 7},
		PairB:          pair{Code: 7},
		OptRef:         &s1,
		OptVal:         nil, // nil pointer skips cross-field rule
		DoublePtr:      &nilInt,
		OptEnd:         &later,
		Ranges:         []nestedRange{{embeddedBounds: embeddedBounds{Min: 2}, Max: 2, Start: utc, End: later}},
	}
	if _, err := cmd.Call(t.Context(), valid); err != nil {
		t.Fatalf("valid input failed: %v", err)
	}

	// Nil target pointer also skips cleanly when OptVal is non-nil.
	nilTarget := valid
	nilTarget.OptRef = nil
	nilTarget.OptVal = &s2
	if _, err := cmd.Call(t.Context(), nilTarget); err != nil {
		t.Fatalf("nil target pointer should skip, got: %v", err)
	}

	invalid := valid
	invalid.Confirm = "wrong"
	invalid.NewPass = "old"
	invalid.Max = 5
	invalid.High = 2
	invalid.Floor = math.NaN()
	invalid.CurDur = 6 * time.Second
	invalid.SameInstant = later
	invalid.FlagB = false
	invalid.PairB = pair{Code: 8}
	invalid.OptVal = &s2
	invalid.DoublePtr = &pFour
	invalid.OptEnd = &utc
	invalid.Ranges = []nestedRange{{embeddedBounds: embeddedBounds{Min: 5}, Max: 4, Start: utc, End: utc}}

	_, err := cmd.Call(t.Context(), invalid)
	want := []string{
		"confirm", "new_pass", "max", "high", "floor", "cur_dur",
		"same_instant", "flag_b", "pair_b", "opt_val", "double_ptr",
		"opt_end", "ranges[0].max", "ranges[0].end",
	}
	if got := validationFieldNames(t, err); !slices.Equal(got, want) {
		t.Fatalf("invalid fields = %q, want %q", got, want)
	}
	for _, msg := range []string{
		"must equal password",
		"must not equal old_pass",
		"must be greater than min",
		"must be at least low",
		"must be less than ceiling",
		"must be at most max_dur",
	} {
		requireError(t, err, msg)
	}
}

func TestCrossFieldValidationBuildErrors(t *testing.T) {
	type ambigA struct{ Shared int }
	type ambigB struct{ Shared int }
	type nonComp struct{ S []int }

	cases := map[string]reflect.Type{
		"empty arg": reflect.TypeFor[struct {
			A string `json:"a" validate:"eqfield="`
		}](),
		"missing target": reflect.TypeFor[struct {
			A string `json:"a" validate:"eqfield=Missing"`
		}](),
		"self reference": reflect.TypeFor[struct {
			Self string `json:"different" validate:"eqfield=Self"`
		}](),
		"unexported target": reflect.TypeFor[struct {
			secret string
			Guess  string `json:"guess" validate:"eqfield=secret"`
		}](),
		"ambiguous promoted": reflect.TypeFor[struct {
			ambigA
			ambigB
			Val int `json:"val" validate:"gtfield=Shared"`
		}](),
		"mismatched types": reflect.TypeFor[struct {
			A int   `json:"a"`
			B int64 `json:"b" validate:"eqfield=A"`
		}](),
		"non-comparable eqfield": reflect.TypeFor[struct {
			A nonComp `json:"a"`
			B nonComp `json:"b" validate:"eqfield=A"`
		}](),
		"non-orderable bool": reflect.TypeFor[struct {
			A bool `json:"a"`
			B bool `json:"b" validate:"gtfield=A"`
		}](),
		"non-orderable struct": reflect.TypeFor[struct {
			A struct{ ID int } `json:"a"`
			B struct{ ID int } `json:"b" validate:"ltfield=A"`
		}](),
	}
	for name, typ := range cases {
		t.Run(name, func(t *testing.T) {
			app := New(channel.Key{}, App{})
			if _, err := app.n.compileInput(typ, true); err == nil {
				t.Fatal("expected build-time validation error")
			}
		})
	}
	t.Run("self reference without index", func(t *testing.T) {
		_, err := compileRuleWithParent(reflect.TypeFor[struct{ A int }](), Field{Name: "A", Type: reflect.TypeFor[int]()}, rule{"eqfield", "A"}, nil)
		requireError(t, err, "cannot reference itself")
	})
	t.Run("nil parent context", func(t *testing.T) {
		_, err := compileRule(rule{"gtfield", "Start"}, reflect.TypeFor[int](), nil)
		requireError(t, err, "requires struct parent context")
	})
}
