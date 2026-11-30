package gowuwu

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu/internal/channel"
)

type ownJSON struct {
	ETag string `http:"header=ETag"`
	ID   int
}

func (ownJSON) MarshalJSON() ([]byte, error) { return []byte("1"), nil }

type order struct {
	ID     int
	Status string
}

func TestResult(t *testing.T) {
	type Order = order
	type outOrder struct {
		Status int `http:"status=201"`
		Order  `result:"*"`
	}
	type comment struct{ Author, Body string }
	type page struct {
		Link string  `http:"header=Link"`
		List []order `result:"*"`
	}
	type Links struct {
		Link string `http:"header=Link"`
	}
	type embedded struct {
		Links
		List []order `result:"*"`
	}
	type hidden struct {
		Link  string `http:"header=Link"`
		Order `result:"*"`
		note  string
		Skip  string `json:"-"`
	}
	type otherTags struct {
		Title string `validate:"required,max=100" jsonschema:"title=Todo" topic:"key=id"`
	}
	type headers struct {
		Link string `http:"header=Link"`
	}
	for _, x := range []struct {
		out  any
		want string
	}{
		{outOrder{201, order{1, "paid"}}, `{"id":1,"status":"paid"}`},
		{time.Unix(0, 0).UTC(), `"1970-01-01T00:00:00Z"`},
		{comment{"a", "hi"}, `{"author":"a","body":"hi"}`},
		{page{"next", []order{{1, "paid"}}}, `[{"id":1,"status":"paid"}]`},
		{embedded{Links{"next"}, []order{{1, "paid"}}}, `[{"id":1,"status":"paid"}]`},
		{hidden{"next", order{1, "paid"}, "a", "b"}, `{"id":1,"status":"paid"}`},
		{otherTags{"Milk"}, `{"title":"Milk"}`},
		{headers{"next"}, `null`},
	} {
		r, err := resultOf(reflect.TypeOf(x.out))
		if err != nil {
			t.Errorf("%T: %v", x.out, err)
			continue
		}
		b, err := JSON(r.of(x.out))
		if got := string(b); got != x.want || err != nil {
			t.Errorf("%T: %s %v, want %s", x.out, got, err, x.want)
		}
	}

	type cookie struct{ Session http.Cookie }
	type stamped struct {
		ETag      string `http:"header=ETag"`
		time.Time `result:"*"`
	}
	type forgotten struct {
		Token string
		Order `result:"*"`
	}
	type forgottenToo struct {
		Status int `http:"status=200"`
		Order
	}
	type twice struct {
		List  []order `result:"*"`
		Order `result:"*"`
	}
	type twoTags struct {
		Link string `http:"header=Link" result:"*"`
	}
	type inside struct {
		Status int       `http:"status=200"`
		List   []headers `result:"*"`
	}
	type private struct {
		link string `http:"header=Link"`
	}
	type word struct {
		Status string `http:"status=200"`
	}
	type failed struct {
		Status int `http:"status=404"`
	}
	type input struct {
		ID int `http:"path=id"`
	}
	type noChannel struct {
		Location string `header:"Location"`
	}
	type oldResult struct {
		List []order `body:"*"`
	}
	type typo struct {
		Location string `http:"haeder=Location"`
	}
	type wrongResult struct {
		List []order `result:""`
	}
	for _, x := range []struct {
		out  any
		want string
	}{
		{cookie{}, "is a cookie"},
		{stamped{}, "its own JSON"},
		{ownJSON{}, "its own JSON"},
		{forgotten{}, "Token has no tag, but other fields do"},
		{forgottenToo{}, "order has no tag, but other fields do"},
		{twice{}, "has two result"},
		{twoTags{}, "keep one"},
		{inside{}, "would be ignored"},
		{private{}, "must be exported"},
		{word{}, "must be an int"},
		{failed{}, "isn't a success status"},
		{input{}, "can't be in an output"},
		{noChannel{}, `write http:"header=Location"`},
		{oldResult{}, `write result:"*"`},
		{typo{}, `http has no "haeder"`},
		{wrongResult{}, "isn't valid"},
	} {
		_, err := resultOf(reflect.TypeOf(x.out))
		if t.Logf("%T: %v", x.out, err); err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(x.want)) {
			t.Errorf("%T: want %q", x.out, x.want)
		}
	}
}

func TestErrorBody(t *testing.T) {
	type good struct {
		Limited[good]
		RetryAfter int `http:"header=Retry-After"`
		Max        int
		Note       string `jsonschema:"title=Note"`
	}
	b, err := JSON((&Error{Data: good{RetryAfter: 60, Max: 500, Note: "x"}}).Body())
	if string(b) != `{"max":500,"note":"x"}` || err != nil {
		t.Error(string(b), err)
	}
	type noData struct{ NotFound[noData] }
	if b := (&Error{Data: noData{}}).Body(); b != nil {
		t.Error(b)
	}
	type status struct {
		Limited[status]
		Status int `http:"status=200"`
	}
	type result struct {
		Limited[result]
		Max int `result:"*"`
	}
	type stamped struct {
		Limited[stamped]
		time.Time
	}
	type cookie struct {
		Limited[cookie]
		Session http.Cookie
	}
	for _, x := range []struct {
		err  any
		want string
	}{
		{status{}, "can't be in an error"}, {result{}, "isn't valid in an error"},
		{stamped{}, "its own JSON"}, {cookie{}, "is a cookie"},
	} {
		if _, err := errorBody(reflect.TypeOf(x.err)); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%T: %v, want %q", x.err, err, x.want)
		}
	}
}

// The public constants must be the numbers of the internal keys.
func TestChannelKeys(t *testing.T) {
	for k, want := range map[channel.Key]Channel{channel.HTTP: HTTP, channel.CLI: CLI, channel.MCP: MCP, channel.Cron: Cron} {
		if Channel(k.ID()) != want {
			t.Error(k, want)
		}
	}
}
