package core

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"unicode"
)

// Redirect is an output that sends an HTTP client to another URL, with no body. The
// other channels cannot redirect, so there the URL is the result:
//
//	func OpenInvoice(ctx context.Context, in OpenInput) (core.Redirect, core.NoErrors) {
//		link, err := origo.FrontendURL(ctx, "/invoices/"+url.PathEscape(in.ID))
//		return core.Redirect{URL: link}, err
//	}
//
// Embed it in an output that also sets a header or a cookie.
//
// URL must be absolute, with the scheme http or https and no control character;
// otherwise the command fails with an internal error. Nothing else about it is checked:
// a URL taken from user input, such as ?next=, is an open redirect, which lets an
// attacker send your users to any site through a link to yours. Take a path instead and
// build the URL with origo.FrontendURL, which keeps the host, or compare it with a list.
// Escape a value inside a path with url.PathEscape, as above, so that it stays one segment.
type Redirect struct {
	URL string `http:"header=Location"`
	// Status is 302 Found when it is 0. Use 303 See Other after a POST, PUT or DELETE,
	// so that every client follows with a GET.
	Status int `http:"status=302,303"`
}

var redirectT = reflect.TypeFor[Redirect]()

var errRedirectURL = errors.New("origo: the URL of a core.Redirect must be an absolute http or https URL without control characters, such as one from origo.FrontendURL")

func checkRedirectURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || strings.ContainsFunc(s, unicode.IsControl) {
		return errRedirectURL // without the URL, whose query can hold a token
	}
	return nil
}

// redirectIn finds the Redirect that t is or embeds.
func redirectIn(t reflect.Type) (index []int, ok bool) {
	if t == redirectT {
		return nil, true
	}
	if t.Kind() != reflect.Struct {
		return nil, false
	}
	for f := range t.Fields() {
		if f.Anonymous {
			if at, ok := redirectIn(f.Type); ok {
				return append(f.Index, at...), true
			}
		}
	}
	return nil, false
}

// checkRedirect returns f, or f with a check of the Redirect in its output. Only
// commands that redirect pay for it.
func checkRedirect[I, O any, L failures](f func(context.Context, I) (O, Result[L])) func(context.Context, I) (O, Result[L]) {
	index, ok := redirectIn(reflect.TypeFor[O]())
	if !ok {
		return f
	}
	field, _ := redirectT.FieldByName("URL")
	index = append(index, field.Index...)
	return func(ctx context.Context, in I) (O, Result[L]) {
		out, failed := f(ctx, in)
		if failed == nil {
			failed = checkRedirectURL(reflect.ValueOf(out).FieldByIndex(index).String())
		}
		return out, failed
	}
}
