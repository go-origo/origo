// Package stripetest is a Stripe API in memory, for the tests of billing/stripe: the calls that
// the driver makes, with the shape of the answers in Stripe's documentation.
package stripetest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Key and Secret are the credentials the server knows.
const (
	Key    = "sk_test_123"
	Secret = "whsec_123"
)

// amount is what one of anything costs, in cents.
const amount = 900

// object is an object of the API.
type object = map[string]any

// Call is a request that the server received.
type Call struct {
	Method, Path, Key string
	Form              url.Values
}

// Answer replaces the answer to a call.
type Answer struct {
	Status int
	Header http.Header
	Body   string
	// Applied makes the call take effect all the same, as when only its answer is lost.
	Applied bool
}

// Server is the API.
type Server struct {
	*httptest.Server
	t testing.TB

	mu       sync.Mutex
	last     int
	calls    []Call
	next     []Answer
	replays  map[string]object // by idempotency key
	objects  map[string]object
	forms    map[string]url.Values // of the checkout sessions
	order    []string              // the IDs of objects, oldest first
	declined bool
}

// New starts an API without any object.
func New(t testing.TB) *Server {
	s := &Server{t: t, replays: map[string]object{}, objects: map[string]object{}, forms: map[string]url.Values{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Answer makes the server answer the next calls so, one each.
func (s *Server) Answer(answers ...Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = append(s.next, answers...)
}

// DeclineCards makes every payment that a call needs fail.
func (s *Server) DeclineCards() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.declined = true
}

// Calls returns the calls since the last time.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

// Edit changes an object as Stripe or somebody in the Dashboard does.
func (s *Server) Edit(id string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.Copy(s.objects[id], fields)
}

// DeleteCustomer deletes a customer as somebody in the Dashboard does, which also cancels the
// subscriptions. Only GET /v1/customers/{id} still knows the customer.
func (s *Server) DeleteCustomer(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.objects {
		if o["object"] == "subscription" && o["customer"] == id {
			o["status"], o["ended_at"] = "canceled", time.Now().Unix()
		}
	}
	s.objects[id] = object{"id": id, "object": "customer", "deleted": true}
}

// AddItem adds an item to a subscription.
func (s *Server) AddItem(subscriptionID, price string, quantity int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub := s.objects[subscriptionID]
	setItems(sub, append(items(sub), s.item(price, quantity, time.Now().AddDate(0, 1, 0))))
}

func (s *Server) id(prefix string) string {
	s.last++
	return prefix + strconv.Itoa(s.last)
}

func (s *Server) add(o object) object {
	id := o["id"].(string)
	s.objects[id] = o
	s.order = append(s.order, id)
	return o
}

func failure(status int, kind, code, param string) (int, object) {
	return status, object{"error": object{
		"type": kind, "code": code, "param": param,
		"message":         "Something about customer@example.com and the card 4242",
		"doc_url":         "https://stripe.com/docs/error-codes/" + code,
		"request_log_url": "https://dashboard.stripe.com/test/logs/req_123",
	}}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	form, err := url.ParseQuery(string(body))
	if r.Method == http.MethodGet {
		form, err = r.URL.Query(), nil
	}
	key := r.Header.Get("Idempotency-Key")
	s.calls = append(s.calls, Call{r.Method, r.URL.Path, key, form})
	w.Header().Set("Request-Id", "req_123")
	if len(s.next) > 0 {
		a := s.next[0]
		s.next = s.next[1:]
		if a.Applied {
			s.reply(r, key, form, err)
		}
		maps.Copy(w.Header(), a.Header)
		w.WriteHeader(a.Status)
		_, _ = io.WriteString(w, a.Body)
		return
	}
	status, answer := s.reply(r, key, form, err)
	if status == http.StatusOK {
		s.compare(r, form, answer)
	}
	out, err := json.Marshal(answer)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(out) //nolint:gosec // G705: JSON for the client of a test
}

// compare sends a call that s accepts to stripe-mock too, at ORIGO_TEST_STRIPE_MOCK_URL. That
// server of Stripe checks the parameters against Stripe's OpenAPI description, and answers with
// an example of the object: a field of answer that it lacks, or has with another type, is one
// that s made up. It knows no state, so it can't replace s.
func (s *Server) compare(r *http.Request, form url.Values, answer object) {
	base := os.Getenv("ORIGO_TEST_STRIPE_MOCK_URL")
	if base == "" {
		return
	}
	call := r.Method + " " + r.URL.Path
	var sent io.Reader
	if r.Method != http.MethodGet {
		sent = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(s.t.Context(), r.Method, base+r.URL.RequestURI(), sent) //nolint:gosec // G704: base is from the environment of the test
	if err != nil {
		s.t.Errorf("%s: %v", call, err)
		return
	}
	req.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: as above
	if err != nil {
		s.t.Errorf("%s: %v", call, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		s.t.Errorf("stripe-mock refuses %s with %v: %d %s, %v", call, form, resp.StatusCode, body, err)
		return
	}
	var example object
	if err := json.Unmarshal(body, &example); err != nil {
		s.t.Errorf("%s: %v", call, err)
		return
	}
	encoded, err := json.Marshal(answer)
	var own object
	if err == nil {
		err = json.Unmarshal(encoded, &own)
	}
	if err != nil {
		s.t.Errorf("%s: %v", call, err)
		return
	}
	for _, difference := range differences("", own, example) {
		s.t.Errorf("%s: %s", call, difference)
	}
}

// differences returns the fields of own that example lacks or has with another type. A null
// says nothing about the type, and the keys of metadata are the caller's.
func differences(path string, own, example any) []string {
	if own == nil || example == nil || path == ".metadata" {
		return nil
	}
	if o, ok := own.(object); ok && o["deleted"] == true {
		return nil // stripe-mock has no example of a deleted object
	}
	if reflect.TypeOf(own) != reflect.TypeOf(example) {
		return []string{fmt.Sprintf("%s is %T here and %T at Stripe", path, own, example)}
	}
	var out []string
	switch own := own.(type) {
	case object:
		for name, value := range own {
			theirs, ok := example.(object)[name]
			if !ok {
				out = append(out, path+"."+name+" is not in the example of Stripe")
				continue
			}
			out = append(out, differences(path+"."+name, value, theirs)...)
		}
	case []any:
		if theirs := example.([]any); len(theirs) > 0 {
			for _, value := range own {
				out = append(out, differences(path+"[]", value, theirs[0])...)
			}
		}
	}
	return out
}

func (s *Server) reply(r *http.Request, key string, form url.Values, err error) (int, object) {
	status, answer := http.StatusOK, s.replays[key]
	switch {
	case r.Header.Get("Authorization") != "Bearer "+Key:
		status, answer = failure(401, "invalid_request_error", "", "")
	case err != nil || r.Header.Get("Stripe-Version") == "" || (r.Method == http.MethodPost) != (key != ""):
		status, answer = failure(400, "invalid_request_error", "parameter_invalid", "")
	case answer == nil:
		status, answer = s.answer(r.Method, strings.TrimPrefix(r.URL.Path, "/v1/"), form)
		if key != "" && status == http.StatusOK {
			s.replays[key] = answer
		}
	}
	return status, answer
}

func (s *Server) answer(method, path string, form url.Values) (int, object) {
	if id := form.Get("customer"); id != "" && (s.objects[id] == nil || s.objects[id]["deleted"] == true) {
		return failure(400, "invalid_request_error", "resource_missing", "customer")
	}
	if after := form.Get("starting_after"); after != "" && s.objects[after] == nil {
		return failure(400, "invalid_request_error", "resource_missing", "starting_after")
	}
	kind, id, _ := strings.Cut(path, "/")
	switch method + " " + path {
	case "POST customers":
		return 200, s.add(object{
			"id": s.id("cus_"), "object": "customer", "created": time.Now().Unix(), "livemode": false,
			"email": form.Get("email"), "name": form.Get("name"), "metadata": object{},
		})
	case "POST checkout/sessions":
		o := s.add(session(s.id("cs_test_"), form))
		s.forms[o["id"].(string)] = form
		return 200, o
	case "POST billing_portal/sessions":
		return 200, object{
			"id": s.id("bps_"), "object": "billing_portal.session", "customer": form.Get("customer"),
			"return_url": form.Get("return_url"), "url": "https://billing.stripe.com/p/session/test_123",
		}
	case "GET subscriptions", "GET invoices":
		return 200, s.list(strings.TrimSuffix(path, "s"), form)
	}
	o := s.objects[id]
	if o == nil || o["object"] != strings.TrimSuffix(kind, "s") {
		return failure(404, "invalid_request_error", "resource_missing", "id")
	}
	switch {
	case method == http.MethodGet:
		return 200, o
	case o["deleted"] == true:
		return failure(404, "invalid_request_error", "resource_missing", "id")
	case kind == "customers" && method == http.MethodPost:
		for _, name := range [...]string{"email", "name"} {
			if form.Has(name) {
				o[name] = form.Get(name)
			}
		}
		return 200, o
	case kind == "subscriptions" && o["status"] == "canceled":
		return failure(404, "invalid_request_error", "resource_missing", "id")
	case kind == "subscriptions" && method == http.MethodDelete:
		now := time.Now().Unix()
		o["status"], o["canceled_at"], o["ended_at"] = "canceled", now, now
		return 200, o
	case kind == "subscriptions" && method == http.MethodPost:
		return s.update(o, form)
	}
	return failure(404, "invalid_request_error", "", "")
}

// list returns the objects of a customer, newest first.
func (s *Server) list(kind string, form url.Values) object {
	limit, _ := strconv.Atoi(form.Get("limit"))
	after, data, more := form.Get("starting_after"), []object{}, false
	for _, id := range slices.Backward(s.order) {
		o := s.objects[id]
		switch {
		case after != "":
			if id == after {
				after = ""
			}
		case o["object"] != kind || o["customer"] != form.Get("customer"):
		case o["status"] == "canceled" && form.Get("status") != "all":
		case len(data) == limit:
			more = true
		default:
			data = append(data, o)
		}
	}
	return object{"object": "list", "url": "/v1/" + kind + "s", "has_more": more, "data": data}
}

func session(id string, form url.Values) object {
	quantity, _ := strconv.Atoi(form.Get("line_items[0][quantity]"))
	total, metadata := amount*quantity, object{}
	if form.Has("subscription_data[trial_period_days]") {
		total = 0
	}
	for name, values := range form {
		if name, ok := strings.CutPrefix(name, "metadata["); ok {
			metadata[strings.TrimSuffix(name, "]")] = values[0]
		}
	}
	o := object{
		"id": id, "object": "checkout.session", "created": time.Now().Unix(), "livemode": false,
		"amount_subtotal": total, "amount_total": total, "currency": "eur", "customer": form.Get("customer"),
		"client_reference_id": nil, "metadata": metadata, "mode": form.Get("mode"), "payment_status": "unpaid",
		"status": "open", "success_url": form.Get("success_url"), "ui_mode": "hosted_page",
		"url": "https://checkout.stripe.com/c/pay/" + id,
	}
	if ref := form.Get("client_reference_id"); ref != "" {
		o["client_reference_id"] = ref
	}
	return o
}

// Pay pays a checkout session, and returns the webhook that Stripe sends for it.
func (s *Server) Pay(sessionID string) (http.Header, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.objects[sessionID]
	form := s.forms[sessionID]
	o["status"], o["payment_status"], o["url"] = "complete", "paid", nil
	if o["amount_total"] == 0 {
		o["payment_status"] = "no_payment_required"
	}
	if o["mode"] == "subscription" {
		now := time.Now()
		sub := object{
			"id": s.id("sub_"), "object": "subscription", "created": now.Unix(), "start_date": now.Unix(),
			"customer": o["customer"], "status": "active", "billing_mode": object{"type": "flexible"},
			"cancel_at": nil, "cancel_at_period_end": false, "canceled_at": nil, "ended_at": nil,
			"trial_start": nil, "trial_end": nil, "livemode": false,
		}
		end := now.AddDate(0, 1, 0)
		if days, _ := strconv.Atoi(form.Get("subscription_data[trial_period_days]")); days > 0 {
			end = now.AddDate(0, 0, days)
			sub["status"], sub["trial_start"], sub["trial_end"] = "trialing", now.Unix(), end.Unix()
		}
		setItems(sub, []object{s.item(form.Get("line_items[0][price]"), 1, end)})
		o["subscription"] = s.add(sub)["id"]
		s.addInvoice(o["customer"].(string), "paid", o["amount_total"].(int))
	}
	return s.event("checkout.session.completed", o)
}

func (s *Server) item(price string, quantity int, end time.Time) object {
	return object{
		"id": s.id("si_"), "object": "subscription_item", "quantity": quantity,
		"current_period_start": time.Now().Unix(), "current_period_end": end.Unix(),
		"price": object{"id": price, "object": "price", "currency": "eur", "unit_amount": amount},
	}
}

func items(sub object) []object { return sub["items"].(object)["data"].([]object) }

func setItems(sub object, data []object) {
	sub["items"] = object{"object": "list", "has_more": false, "data": data}
}

// AddInvoice adds an invoice in one of Stripe's states and returns its ID.
func (s *Server) AddInvoice(customer, status string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addInvoice(customer, status, amount)
}

func (s *Server) addInvoice(customer, status string, total int) string {
	id := s.id("in_")
	o := object{
		"id": id, "object": "invoice", "created": time.Now().Unix(), "currency": "eur", "customer": customer,
		"customer_email": "customer@example.com", "status": status, "total": total, "amount_due": total,
		"number": "ABCD-" + id[len("in_"):], "hosted_invoice_url": "https://invoice.stripe.com/i/" + id,
	}
	if status == "draft" {
		o["number"], o["hosted_invoice_url"] = nil, nil
	}
	s.add(o)
	return id
}

func (s *Server) update(sub object, form url.Values) (int, object) {
	if form.Has("cancel_at") && form.Has("cancel_at_period_end") {
		return failure(400, "invalid_request_error", "", "cancel_at")
	}
	data := slices.Clone(items(sub))
	if form.Has("items[0][price]") {
		if s.declined && form.Get("payment_behavior") == "error_if_incomplete" {
			return failure(402, "card_error", "card_declined", "")
		}
		data = nil
		for i, item := range items(sub) {
			field := fmt.Sprintf("items[%d]", i)
			if form.Get(field+"[id]") != item["id"] {
				return failure(400, "invalid_request_error", "resource_missing", field+"[id]")
			}
			if form.Get(field+"[deleted]") == "true" {
				continue
			}
			item = maps.Clone(item)
			item["price"] = object{"id": form.Get(field + "[price]"), "object": "price"}
			item["quantity"], _ = strconv.Atoi(form.Get(field + "[quantity]"))
			data = append(data, item)
		}
	}
	switch end := items(sub)[0]["current_period_end"]; {
	case form.Get("cancel_at_period_end") == "true":
		sub["cancel_at_period_end"], sub["cancel_at"], sub["canceled_at"] = true, end, time.Now().Unix()
	case form.Has("cancel_at_period_end"), form.Has("cancel_at"):
		sub["cancel_at_period_end"], sub["cancel_at"], sub["canceled_at"] = false, nil, nil
	}
	setItems(sub, data)
	return 200, sub
}

// Event returns the webhook that Stripe sends about an object.
func (s *Server) Event(kind, id string) (http.Header, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.event(kind, s.objects[id])
}

func (s *Server) event(kind string, o object) (http.Header, []byte) {
	body, err := json.Marshal(object{
		"id": s.id("evt_"), "object": "event", "api_version": "2026-12-16.endive", "created": time.Now().Unix(),
		"type": kind, "livemode": false, "pending_webhooks": 1, "data": object{"object": o},
		"request": object{"id": nil, "idempotency_key": nil},
	})
	if err != nil {
		panic(err)
	}
	return http.Header{"Stripe-Signature": {Sign(body, time.Now(), Secret)}}, body
}

// Sign returns the header Stripe-Signature of body with a signature of each secret.
func Sign(body []byte, at time.Time, secrets ...string) string {
	header := "t=" + strconv.FormatInt(at.Unix(), 10)
	for _, secret := range secrets {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
		header += ",v1=" + hex.EncodeToString(mac.Sum(nil))
	}
	return header + ",v0=" + strings.Repeat("0", 64) + ",secret=whsec_****,destination=we_123"
}
