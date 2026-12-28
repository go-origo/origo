package billing

import (
	_ "embed" // for the page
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
	mux.HandleFunc("GET "+fakePath+"checkout/{id}", f.showCheckout)
	mux.HandleFunc("POST "+fakePath+"checkout/{id}/{action}", f.settleCheckout)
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

func (f *fake) checkoutOf(r *http.Request) (fakeCheckout, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.checkouts[r.PathValue("id")]
	if k == nil {
		return fakeCheckout{}, false
	}
	return *k, true
}

const restarted = "The app was started again, and this page is of an earlier run. Open a new one from the app."

func (f *fake) showCheckout(w http.ResponseWriter, r *http.Request) {
	k, ok := f.checkoutOf(r)
	if !ok {
		show(w, http.StatusNotFound, fakeView{Message: restarted})
		return
	}
	show(w, http.StatusOK, fakeView{Checkout: &k, Path: r.URL.EscapedPath()})
}

func (f *fake) settleCheckout(w http.ResponseWriter, r *http.Request) {
	k, ok := f.checkoutOf(r)
	action := r.PathValue("action")
	if !ok || action != "pay" && action != "decline" {
		show(w, http.StatusNotFound, fakeView{Message: restarted})
		return
	}
	if err := f.Settle(k.CustomerID, k.ID, action == "pay"); err != nil {
		show(w, http.StatusInternalServerError, fakeView{Message: err.Error()})
		return
	}
	to := k.SuccessURL
	if action == "decline" {
		to = k.CancelURL
	}
	if to == "" { // without BILLING_RETURN_URL the page says how it ended
		to = fakePath + "checkout/" + k.ID
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (f *fake) showPortal(w http.ResponseWriter, r *http.Request) {
	c, err := f.customer(r.Context(), r.PathValue("customer"))
	defer f.mu.Unlock()
	if err != nil || c == nil {
		show(w, http.StatusNotFound, fakeView{Message: restarted})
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
	if err := f.Simulate(customer, r.PathValue("subscription"), r.PathValue("action")); err != nil {
		show(w, http.StatusInternalServerError, fakeView{Message: err.Error()})
		return
	}
	http.Redirect(w, r, portalPath(customer), http.StatusSeeOther) //nolint:gosec // G710: a path of this app with the ID escaped
}
