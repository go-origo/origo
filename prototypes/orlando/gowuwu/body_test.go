package gowuwu

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

type ownJSON struct {
	ETag string `header:"ETag"`
	ID   int
}

func (ownJSON) MarshalJSON() ([]byte, error) { return []byte("1"), nil }

type order struct {
	ID     int
	Status string
}

func TestBody(t *testing.T) {
	type Order = order
	type outOrder struct {
		Status int `status:"201"`
		Order
	}
	type mail struct{ To, Body string }
	type page struct {
		Link string  `header:"Link"`
		List []order `body:"*"`
	}
	type mixed struct {
		Status int `status:"200"`
		Order
		Total int
	}
	for _, x := range []struct {
		out  any
		want string
	}{
		{outOrder{201, order{1, "paid"}}, `{"id":1,"status":"paid"}`},
		{time.Unix(0, 0).UTC(), `"1970-01-01T00:00:00Z"`},
		{mail{"a", "hi"}, `{"to":"a","body":"hi"}`},
		{page{"next", []order{{1, "paid"}}}, `[{"id":1,"status":"paid"}]`},
		{mixed{200, order{1, "paid"}, 5}, `{"id":1,"status":"paid","total":5}`},
	} {
		plan, err := bodyPlan(reflect.TypeOf(x.out))
		if err != nil {
			t.Errorf("%T: %v", x.out, err)
			continue
		}
		b, err := JSON(plan.of(x.out))
		if got := string(b); got != x.want || err != nil {
			t.Errorf("%T: %s %v, want %s", x.out, got, err, x.want)
		}
	}

	type cookie struct{ Session http.Cookie }
	type stamped struct {
		ETag string `header:"ETag"`
		time.Time
	}
	type both struct {
		List  []order `body:"*"`
		Total int
	}
	type twice struct {
		Link string `header:"Link"`
		Order
		ID int
	}
	for _, x := range []struct {
		out  any
		want string
	}{
		{cookie{}, "is a cookie"},
		{stamped{}, "its own JSON"},
		{ownJSON{}, "its tags would be ignored"},
		{both{}, "can't be in the body too"},
		{twice{}, "two body fields called ID"},
	} {
		if _, err := bodyPlan(reflect.TypeOf(x.out)); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%T: %v, want %q", x.out, err, x.want)
		}
	}
}
