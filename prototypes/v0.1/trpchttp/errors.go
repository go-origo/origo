package trpc

import (
	"errors"
	"log/slog"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type code struct {
	name string
	rpc  int
}

// codes has tRPC's codes by HTTP status. PARSE_ERROR is also a 400.
var codes = map[int]code{
	400: {"BAD_REQUEST", -32600}, 401: {"UNAUTHORIZED", -32001}, 402: {"PAYMENT_REQUIRED", -32002},
	403: {"FORBIDDEN", -32003}, 404: {"NOT_FOUND", -32004}, 405: {"METHOD_NOT_SUPPORTED", -32005},
	408: {"TIMEOUT", -32008}, 409: {"CONFLICT", -32009}, 412: {"PRECONDITION_FAILED", -32012},
	413: {"PAYLOAD_TOO_LARGE", -32013}, 415: {"UNSUPPORTED_MEDIA_TYPE", -32015},
	422: {"UNPROCESSABLE_CONTENT", -32022}, 428: {"PRECONDITION_REQUIRED", -32028},
	429: {"TOO_MANY_REQUESTS", -32029}, 499: {"CLIENT_CLOSED_REQUEST", -32099},
	500: {"INTERNAL_SERVER_ERROR", -32603}, 501: {"NOT_IMPLEMENTED", -32603}, 502: {"BAD_GATEWAY", -32603},
	503: {"SERVICE_UNAVAILABLE", -32603}, 504: {"GATEWAY_TIMEOUT", -32603},
}

// COPIED from web, where both are private.
var statuses = map[gowuwu.Kind]int{
	gowuwu.KindInvalid:         400,
	gowuwu.KindUnauthenticated: 401,
	gowuwu.KindForbidden:       403,
	gowuwu.KindNotFound:        404,
	gowuwu.KindConflict:        409,
	gowuwu.KindLimited:         429,
	gowuwu.KindUnavailable:     503,
	gowuwu.KindTimeout:         504,
}

func statusOf(e *gowuwu.Error) int {
	if s, ok := e.Find[web.Status](); ok && codes[int(s)].name != "" { // tRPC has no other statuses
		return int(s)
	}
	if s := statuses[e.Kind]; s != 0 {
		return s
	}
	return 500
}

var (
	errInternal = &gowuwu.Error{Kind: gowuwu.KindInternal, Detail: "internal error"} // COPIED
	errParse    = gowuwu.Invalid("the input is not valid JSON").With(code{"PARSE_ERROR", -32700})
	errRead     = gowuwu.Invalid("the body can't be read")
	errTooLarge = gowuwu.Invalid("the body is too large").With(web.Status(413))
	errBodyKind = gowuwu.Invalid("send JSON").With(web.Status(415))
	errMethod   = gowuwu.Invalid("use GET for queries and subscriptions, and POST for mutations").With(web.Status(405))
	errBatch    = gowuwu.Invalid("a subscription can't be in a batch")
	errTooMany  = gowuwu.Invalid("the batch has too many calls")
)

// failure is tRPC's error shape. Its data can have more fields, as with errorFormatter.
type failure struct {
	Message string
	Code    int
	Data    failureData
}

type failureData struct {
	Code       string
	HTTPStatus int
	Path       string              `json:"path,omitempty"`
	Fields     []gowuwu.FieldError `json:"fields,omitempty"`
}

func failed(err error, path string) *failure {
	e, ok := errors.AsType[*gowuwu.Error](err)
	if !ok { // from send: Run neither hides it nor logs it
		slog.Error("trpc: no reply", "procedure", path, "error", err)
		e = errInternal
	}
	c, ok := e.Find[code]()
	if !ok {
		c = codes[statusOf(e)]
	}
	return &failure{e.Detail, c.rpc, failureData{c.name, statusOf(e), path, e.Fields}}
}
