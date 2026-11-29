package bodyrule

import (
	"encoding"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"
)

var (
	jsonM = reflect.TypeFor[json.Marshaler]()
	textM = reflect.TypeFor[encoding.TextMarshaler]()
	cook  = reflect.TypeFor[http.Cookie]()
)

func custom(t reflect.Type) bool {
	p := reflect.PointerTo(t)
	return p.Implements(jsonM) || p.Implements(textM)
}

type plan struct {
	whole  []int // the field with body:"*"
	fields []reflect.StructField
	at     [][]int
	meta   []string
}

// One rule: a field with a status or header tag is a detail, every other field is the body.
func planOf(t reflect.Type) (*plan, error) {
	p := &plan{}
	seen := map[string]bool{}
	var walk func(t reflect.Type, at []int) error
	walk = func(t reflect.Type, at []int) error {
		for i := range t.NumField() {
			f := t.Field(i)
			idx := append(append([]int{}, at...), i)
			_, st := f.Tag.Lookup("status")
			_, hd := f.Tag.Lookup("header")
			switch {
			case st || hd:
				p.meta = append(p.meta, f.Name)
			case f.Tag.Get("body") == "*":
				p.whole = idx
			case !f.IsExported() && !f.Anonymous:
			case f.Type == cook:
				return fmt.Errorf("%v.%s is a cookie: add header:\"Set-Cookie\"", t, f.Name)
			case f.Anonymous && f.Type.Kind() == reflect.Struct && custom(f.Type):
				return fmt.Errorf("%v.%s has its own JSON, so its fields can't be mixed: give it a name and body:\"*\"", t, f.Name)
			case f.Anonymous && f.Type.Kind() == reflect.Struct:
				if err := walk(f.Type, idx); err != nil {
					return err
				}
			default:
				if seen[f.Name] {
					return fmt.Errorf("two body fields are called %s", f.Name)
				}
				seen[f.Name] = true
				f.Anonymous, f.Offset, f.Index = false, 0, nil
				p.fields, p.at = append(p.fields, f), append(p.at, idx)
			}
		}
		return nil
	}
	if t.Kind() != reflect.Struct || custom(t) && t.Name() != "" && !hasMeta(t) {
		return nil, nil // the value is the body
	}
	if err := walk(t, nil); err != nil {
		return nil, err
	}
	if p.whole != nil && len(p.fields) > 0 {
		return nil, fmt.Errorf("%v has a body:\"*\" field and other body fields: %s", t, p.fields[0].Name)
	}
	return p, nil
}

func hasMeta(t reflect.Type) bool {
	for i := range t.NumField() {
		_, a := t.Field(i).Tag.Lookup("status")
		_, b := t.Field(i).Tag.Lookup("header")
		if a || b {
			return true
		}
	}
	return false
}

func body(v any) string {
	rv := reflect.ValueOf(v)
	p, err := planOf(rv.Type())
	if err != nil {
		return "BUILD ERROR: " + err.Error()
	}
	var out any
	switch {
	case p == nil:
		out = v
	case p.whole != nil:
		out = rv.FieldByIndex(p.whole).Interface()
	case len(p.fields) == 0:
		return "(no body)"
	default:
		s := reflect.New(reflect.StructOf(p.fields)).Elem()
		for i, at := range p.at {
			s.Field(i).Set(rv.FieldByIndex(at))
		}
		out = s.Interface()
	}
	b, err := json.Marshal(out)
	return fmt.Sprint(string(b), errText(err))
}
func errText(err error) string {
	if err != nil {
		return " " + err.Error()
	}
	return ""
}

type Todo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}
type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Todo
}
type Order struct {
	ID     int
	Status string
}
type OrderCreated struct {
	Status int `status:"201"`
	Order
}
type Page struct {
	Link  string `header:"Link"`
	Todos []Todo `body:"*"`
}
type PageNoTag struct {
	Link  string `header:"Link"`
	Todos []Todo
}
type LogoutOut struct {
	Session http.Cookie `header:"Set-Cookie"`
}
type Forgot struct{ Session http.Cookie }
type Email struct{ To, Body string }
type Stamped struct {
	ETag string `header:"ETag"`
	time.Time
}
type ForgotHeader struct {
	Location string
	Todo
}
type Mixed struct {
	Todos []Todo `body:"*"`
	Total int
}

func TestBody(t *testing.T) {
	todo := Todo{1, "Milk"}
	show := func(n string, v any) {
		naive, _ := json.Marshal(v)
		t.Logf("%-28s %s\n%42s plain json: %s", n, body(v), "", naive)
	}
	show("Todo", todo)
	show("Created{Todo embedded}", Created{201, "/todos/1", todo})
	show("OrderCreated (2 Status)", OrderCreated{201, Order{1, "paid"}})
	show("Page body:\"*\"", Page{"next", []Todo{todo}})
	show("Page without body tag", PageNoTag{"next", []Todo{todo}})
	show("LogoutOut", LogoutOut{http.Cookie{Name: "s"}})
	show("cookie, tag forgotten", Forgot{})
	show("Email{To, Body}", Email{"a", "hi"})
	show("embedded time.Time", Stamped{"x", time.Unix(0, 0).UTC()})
	show("header tag forgotten", ForgotHeader{"/todos/1", todo})
	show("body:\"*\" and another field", Mixed{[]Todo{todo}, 1})
	c := Created{Todo: todo}
	t.Log("in Go:", c.ID, c.Title, "| OrderCreated.Status is", reflect.TypeOf(OrderCreated{}.Status))
}
