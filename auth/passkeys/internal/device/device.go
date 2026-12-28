// Package device is a device with passkeys in software, for tests.
package device

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
)

// Device creates passkeys and signs with them, as the browser on a page of Origin does. The
// other fields make it behave badly.
type Device struct {
	Origin       string
	TopOrigin    string // the page around that of Origin
	SignCount    uint32 // each signature adds 1, unless it is 0
	Unverified   bool   // it does not check who uses it
	NoUserHandle bool
	SelfAttested bool // it signs a new passkey with its own key
	Certified    bool // it adds a certificate to that signature

	mu   sync.Mutex
	keys []key
}

type key struct {
	id, userHandle []byte
	rpID           string
	private        *ecdsa.PrivateKey
}

// Unnamed is the TopOrigin of a browser that does not tell which page is around the other.
const Unnamed = "unnamed"

// The errors of a browser.
var (
	ErrExcluded = errors.New("the device already has a passkey of the user")
	ErrNoKey    = errors.New("the device has no passkey for these options")
)

const present, verified, backupEligible, backedUp, attested = 0x01, 0x04, 0x08, 0x10, 0x40

type encoded = protocol.URLEncodedBase64

type descriptor struct {
	ID encoded `json:"id"`
}

// Create answers creation options with a new passkey.
func (d *Device) Create(options []byte) ([]byte, error) {
	var o struct {
		RP                 struct{ ID string } `json:"rp"`
		User               descriptor          `json:"user"`
		Challenge          encoded             `json:"challenge"`
		ExcludeCredentials []descriptor        `json:"excludeCredentials"`
	}
	if err := json.Unmarshal(options, &o); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.find(o.RP.ID, o.ExcludeCredentials) != nil {
		return nil, ErrExcluded
	}
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	k := key{id: []byte(rand.Text()), userHandle: o.User.ID, rpID: o.RP.ID, private: private}
	d.keys = append(d.keys, k)

	point, err := private.PublicKey.Bytes() // 0x04, X, Y
	if err != nil {
		return nil, err
	}
	public, err := webauthncbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: point[1:33], -3: point[33:]}) // COSE: EC2, ES256, P-256
	if err != nil {
		return nil, err
	}
	data := d.authenticatorData(k, attested)
	data = append(data, make([]byte, 16)...)                      // the AAGUID of a device that does not tell its model
	data = binary.BigEndian.AppendUint16(data, uint16(len(k.id))) //nolint:gosec // G115: 26 bytes
	data = append(append(data, k.id...), public...)
	client, err := d.clientData("webauthn.create", o.Challenge)
	if err != nil {
		return nil, err
	}
	format, statement := "none", map[string]any{}
	if d.SelfAttested || d.Certified {
		signature, err := sign(k, data, client)
		if err != nil {
			return nil, err
		}
		format, statement = "packed", map[string]any{"alg": -7, "sig": signature}
		if d.Certified {
			statement["x5c"] = [][]byte{{0}}
		}
	}
	object, err := webauthncbor.Marshal(map[string]any{"fmt": format, "attStmt": statement, "authData": data})
	if err != nil {
		return nil, err
	}
	return credential(k, map[string]any{"clientDataJSON": client, "attestationObject": encoded(object), "transports": []string{"internal"}})
}

// Get answers request options with the newest passkey they allow.
func (d *Device) Get(options []byte) ([]byte, error) {
	var o struct {
		RPID             string       `json:"rpId"`
		Challenge        encoded      `json:"challenge"`
		AllowCredentials []descriptor `json:"allowCredentials"`
	}
	if err := json.Unmarshal(options, &o); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	allowed := o.AllowCredentials
	if len(allowed) == 0 {
		for _, k := range d.keys {
			allowed = append(allowed, descriptor{k.id})
		}
	}
	k := d.find(o.RPID, allowed)
	if k == nil {
		return nil, ErrNoKey
	}
	if d.SignCount > 0 {
		d.SignCount++
	}
	client, err := d.clientData("webauthn.get", o.Challenge)
	if err != nil {
		return nil, err
	}
	data := d.authenticatorData(*k, 0)
	signature, err := sign(*k, data, client)
	if err != nil {
		return nil, err
	}
	response := map[string]any{"clientDataJSON": client, "authenticatorData": encoded(data), "signature": encoded(signature)}
	if !d.NoUserHandle {
		response["userHandle"] = encoded(k.userHandle)
	}
	return credential(*k, response)
}

func sign(k key, data, client []byte) ([]byte, error) {
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(bytes.Clone(data), clientHash[:]...))
	return ecdsa.SignASN1(rand.Reader, k.private, digest[:])
}

// find returns the newest passkey for rpID that is in list, or nil.
func (d *Device) find(rpID string, list []descriptor) *key {
	for i := range slices.Backward(d.keys) {
		k := &d.keys[i]
		if k.rpID == rpID && slices.ContainsFunc(list, func(c descriptor) bool { return bytes.Equal(c.ID, k.id) }) {
			return k
		}
	}
	return nil
}

func (d *Device) authenticatorData(k key, flags byte) []byte {
	flags |= present
	if !d.Unverified {
		flags |= verified
	}
	if d.SignCount == 0 { // a passkey that syncs
		flags |= backupEligible | backedUp
	}
	rp := sha256.Sum256([]byte(k.rpID))
	return binary.BigEndian.AppendUint32(append(rp[:], flags), d.SignCount)
}

func (d *Device) clientData(kind string, challenge encoded) (encoded, error) {
	data := map[string]any{"type": kind, "challenge": challenge, "origin": d.Origin, "crossOrigin": d.TopOrigin != ""}
	if d.TopOrigin != "" && d.TopOrigin != Unnamed {
		data["topOrigin"] = d.TopOrigin
	}
	return json.Marshal(data)
}

func credential(k key, response map[string]any) ([]byte, error) {
	return json.Marshal(map[string]any{
		"id": encoded(k.id), "rawId": encoded(k.id), "type": "public-key", "response": response,
		"clientExtensionResults": map[string]any{}, "authenticatorAttachment": "platform",
	})
}
