// Package passkeytest helps to test apps that use origo/auth/passkeys, without a browser. The
// app needs HASH_KEY in its tests too.
package passkeytest

import (
	"cmp"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/go-origo/origo/auth/passkeys"
	"github.com/go-origo/origo/auth/passkeys/internal/device"
)

// Device is the browser and the fingerprint reader of a user. It keeps the passkeys it
// creates, as a phone does.
type Device struct {
	t      testing.TB
	origin string
	device device.Device
}

// NewDevice returns a device without passkeys, on a page of origin: APP_FRONTEND_URL,
// http://localhost:8080 by default.
//
//	phone := passkeytest.NewDevice(t, "http://localhost:8080")
//	var options passkeys.Options
//	browser.HTTP("GET /user/passkeys/options").OK().Decode(&options)
//	browser.HTTP("POST /user/passkeys", origotest.JSON(account.RegisterInput{Name: "Phone", Credential: phone.Create(options)})).OK()
func NewDevice(t testing.TB, origin string) *Device {
	return &Device{t: t, origin: origin, device: device.Device{Origin: origin}}
}

// Create answers the options of passkeys.RegisterOptions with a new passkey. The test fails
// where a browser refuses, such as for a user whose passkey the device has already.
func (d *Device) Create(options passkeys.Options) passkeys.Credential {
	d.t.Helper()
	return d.answer(options, d.device.Create)
}

// Get answers the options of passkeys.LoginOptions or passkeys.ConfirmOptions with the newest
// passkey they allow. The test fails where a browser finds none.
func (d *Device) Get(options passkeys.Options) passkeys.Credential {
	d.t.Helper()
	return d.answer(options, d.device.Get)
}

func (d *Device) answer(options passkeys.Options, sign func([]byte) ([]byte, error)) passkeys.Credential {
	d.t.Helper()
	var o struct {
		RPID string              `json:"rpId"`
		RP   struct{ ID string } `json:"rp"`
	}
	if err := json.Unmarshal(options.Options, &o); err != nil {
		d.t.Fatalf("passkeytest: these are not the options of passkeys: %v", err)
	}
	id := cmp.Or(o.RPID, o.RP.ID)
	if u, err := url.Parse(d.origin); err != nil || id == "" || u.Hostname() != id && !strings.HasSuffix(u.Hostname(), "."+id) {
		d.t.Fatalf("passkeytest: a page of %q can't use the passkeys of %q: see passkeys.Config.RelyingPartyID", d.origin, id)
	}
	credential, err := sign(options.Options)
	if err != nil {
		d.t.Fatalf("passkeytest: %v", err)
	}
	return credential
}
