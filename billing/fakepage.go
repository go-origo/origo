package billing

import (
	_ "embed" // for the page
	"errors"
	"html/template"
	"net/http"
	"strings"
)

//go:embed fakepage.html
var fakeHTML string

var fakePage = template.Must(template.New("fake").Parse(fakeHTML))

// fakeView is what the page shows: a checkout, a portal or only a message.
type fakeView struct {
	Message string
	// Path is where the buttons post to.
	Path          string
	Checkout      *fakeCheckout
	Portal        bool
	ReturnURL     string
	Subscriptions []Subscription
	Invoices      []Invoice
	Actions       []string
}

// middleware serves the pages of the fake in front of the app.
func (f *fake) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, fakePath) {
			f.page.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (f *fake) pages() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+fakePath+"checkout/{checkout}", f.showCheckout)
	mux.HandleFunc("POST "+fakePath+"checkout/{checkout}/{action}", f.settleCheckout)
	mux.HandleFunc("GET "+fakePath+"portal/{customer}", f.showPortal)
	mux.HandleFunc("POST "+fakePath+"portal/{customer}/{subscription}/{action}", f.usePortal)
	return http.NewCrossOriginProtection().Handler(mux)
}

func show(w http.ResponseWriter, status int, v fakeView) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = fakePage.Execute(w, v) // the browser is gone
}

// fail shows why there is no page.
func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, errFakeCheckout) || errors.Is(err, errFakeCustomer) {
		status = http.StatusNotFound
	}
	show(w, status, fakeView{Message: err.Error()})
}

func (f *fake) showCheckout(w http.ResponseWriter, r *http.Request) {
	k, err := f.checkoutAt(r.Context(), r.PathValue("checkout"))
	if err != nil {
		fail(w, err)
		return
	}
	show(w, http.StatusOK, fakeView{Checkout: &k, Path: r.URL.EscapedPath()})
}

func (f *fake) settleCheckout(w http.ResponseWriter, r *http.Request) {
	page, action := r.PathValue("checkout"), r.PathValue("action")
	k, err := f.checkoutAt(r.Context(), page)
	if err == nil && action != "pay" && action != "decline" {
		err = errFakeCheckout
	}
	if err != nil {
		fail(w, err)
		return
	}
	path := fakePath + "checkout/" + page
	if err := f.Settle(k.CustomerID, k.ID, action == "pay"); err != nil {
		v := fakeView{Message: err.Error()}
		if k, err := f.checkoutAt(r.Context(), page); err == nil {
			v.Checkout, v.Path = &k, path
		}
		show(w, http.StatusInternalServerError, v)
		return
	}
	to := k.SuccessURL
	if action == "decline" {
		to = k.CancelURL
	}
	if to == "" { // without BILLING_RETURN_URL the page says how it ended
		to = path
	}
	http.Redirect(w, r, to, http.StatusSeeOther) //nolint:gosec // G710: only in development, and the click was on this page
}

func (f *fake) showPortal(w http.ResponseWriter, r *http.Request) {
	c, err := f.customer(r.Context(), r.PathValue("customer"))
	defer f.mu.Unlock()
	if err == nil && c == nil {
		err = errFakeCustomer
	}
	if err != nil {
		fail(w, err)
		return
	}
	v := fakeView{
		Portal: true, Path: r.URL.EscapedPath(), ReturnURL: c.returnURL, Invoices: c.invoices,
		Actions: []string{"renew", "fail", "end-trial", "cancel", "resume"},
	}
	for _, s := range c.subs {
		v.Subscriptions = append(v.Subscriptions, s.at(f.now()))
	}
	show(w, http.StatusOK, v)
}

func (f *fake) usePortal(w http.ResponseWriter, r *http.Request) {
	customer := r.PathValue("customer")
	_, err := f.customer(r.Context(), customer) // Simulate changes the latest state
	f.mu.Unlock()
	if err == nil {
		err = f.Simulate(customer, r.PathValue("subscription"), r.PathValue("action"))
	}
	if err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, portalPath(customer), http.StatusSeeOther) //nolint:gosec // G710: a path of this app with the ID escaped
}
