package passkeys

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

// Options is the output of the first step. Its JSON is {"options": {...}}, as
// @laravel/passkeys expects it. Other frontends pass options to
// PublicKeyCredential.parseCreationOptionsFromJSON or parseRequestOptionsFromJSON, or to
// startRegistration or startAuthentication of SimpleWebAuthn.
type Options struct {
	Options jsontext.Value `json:"options"`
}

// Credential is what the browser returns for Options, the PublicKeyCredential as JSON. Take
// it as the field credential of the second step.
type Credential = jsontext.Value

const (
	registrationKey = "_passkeys.registration"
	verificationKey = "_passkeys.verification"

	badFormat           = "Invalid credential format."
	registrationExpired = "Passkey registration session expired. Please try again."
	verificationExpired = "Passkey verification session expired. Please try again."
	notRegistered       = "Unable to register passkey. Please try again."
	taken               = "Unable to register this passkey."
	notVerified         = "Unable to verify passkey. Please try again."
	unknown             = "Passkey not recognized. It may have been removed from your account."
	unusable            = "This passkey can no longer be used. Please remove it from your account and register a new one."
	noLogin             = "Unable to sign in with this account."
)

// algorithms are the kinds of keys a passkey may have: ES256, which most devices use, and
// RS256 for older versions of Windows Hello.
var algorithms = []protocol.CredentialParameter{
	{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgES256},
	{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgRS256},
}

// RegisterOptions returns the options to add a passkey to user, the logged-in one. Put its
// command behind auth.Auth.RequirePassword, as well as those of Register and Delete.
//
// The browser shows the columns name and email of the user. The methods PasskeyDisplayName()
// string and PasskeyUsername() string of the model replace them.
func RegisterOptions[U auth.Authenticatable](ctx context.Context, user *U) (Options, error) {
	c, err := started(ctx)
	if err != nil {
		return Options{}, err
	}
	handle, err := userHandle(ctx, c, user)
	if err != nil {
		return Options{}, err
	}
	existing, err := descriptors(ctx, (*user).AuthIdentifier())
	if err != nil {
		return Options{}, err
	}
	username, displayName := names(*user)
	challenge, err := begin(ctx, registrationKey, handle)
	if err != nil {
		return Options{}, err
	}
	return encode(protocol.PublicKeyCredentialCreationOptions{
		// The name is required but deprecated: browsers do not show it.
		RelyingParty: protocol.RelyingPartyEntity{ID: c.RelyingPartyID, CredentialEntity: protocol.CredentialEntity{Name: c.RelyingPartyID}},
		User: protocol.UserEntity{
			ID: protocol.URLEncodedBase64(handle), DisplayName: displayName,
			CredentialEntity: protocol.CredentialEntity{Name: username},
		},
		Challenge:             challenge,
		Parameters:            algorithms,
		Timeout:               int(c.Timeout / time.Millisecond),
		CredentialExcludeList: existing,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			// The device keeps the passkey, so that a login needs no user name.
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
		Attestation: protocol.PreferNoAttestation,
	})
}

// Register checks the credential made with the options of RegisterOptions and stores it as a
// passkey of user. name is what the user calls it, such as "My MacBook": validate it with
// validate:"required,max=255". A credential it refuses is a validation error on "credential".
// It dispatches Registered.
func Register[U auth.Authenticatable](ctx context.Context, user *U, name string, credential Credential) (Passkey, error) {
	c, err := started(ctx)
	if err != nil {
		return Passkey{}, err
	}
	created, err := protocol.ParseCredentialCreationResponseBytes(credential)
	if err != nil || !attestable(created.Response.AttestationObject) {
		return Passkey{}, invalid(badFormat)
	}
	stored, err := take(ctx, registrationKey, registrationExpired)
	if err != nil {
		return Passkey{}, err
	}
	handle, err := userHandle(ctx, c, user)
	if err != nil {
		return Passkey{}, err
	}
	if stored.UserHandle != handle {
		return Passkey{}, invalid(registrationExpired) // another user logged in meanwhile
	}
	client := created.Response.CollectedClientData
	_, err = created.Verify(stored.Challenge, c.RelyingPartyID, c.AllowedOrigins, nil, c.AllowedTopOrigins, protocol.TopOriginExplicitVerificationMode,
		namesTop(client), true, true, nil, algorithms, protocol.AttestationPolicy{}, protocol.SignaturePolicy{})
	data := created.Response.AttestationObject.AuthData
	if err = consistent(err, data.Flags); err != nil {
		return Passkey{}, refused(ctx, err, client, notRegistered)
	}
	passkey, err := insert(ctx, (*user).AuthIdentifier(), name, created.RawID, record{
		PublicKey: data.AttData.CredentialPublicKey, SignCount: data.Counter, UserHandle: handle, AAGUID: data.AttData.AAGUID,
	})
	if errors.Is(err, db.ErrConflict) {
		return Passkey{}, invalid(taken)
	} else if err != nil {
		return Passkey{}, err
	}
	dispatch(ctx, Registered[U]{User: *user, Passkey: passkey})
	return passkey, nil
}

// LoginOptions returns the options to log in with a passkey. The device lets the user choose
// one, so nobody types an email.
func LoginOptions(ctx context.Context) (Options, error) { return verifyOptions(ctx, "") }

// Verify checks the credential made with the options of LoginOptions and returns its user.
// Follow it with auth.Login, unless the account may not log in. A credential it refuses is a
// validation error on "credential", and so is one of a user that auth.Config.Users does not
// find. It dispatches Verified.
func Verify[U auth.Authenticatable](ctx context.Context, credential Credential) (*U, error) {
	return verify[U](ctx, credential, "")
}

// ConfirmOptions returns the options to confirm with a passkey of user, the logged-in one.
func ConfirmOptions[U auth.Authenticatable](ctx context.Context, user *U) (Options, error) {
	return verifyOptions(ctx, (*user).AuthIdentifier())
}

// Confirm is auth.ConfirmPassword with a passkey: it checks the credential made with the
// options of ConfirmOptions, which must be a passkey of user, the logged-in one, and lets
// them through auth.Auth.RequirePassword. It refuses credentials as Verify does.
func Confirm[U auth.Authenticatable](ctx context.Context, user *U, credential Credential) error {
	id := (*user).AuthIdentifier()
	if auth.ID(ctx) != id {
		return errors.New("passkeys: Confirm needs the logged-in user")
	}
	if _, err := verify[U](ctx, credential, id); err != nil {
		return err
	}
	return auth.MarkPasswordConfirmed(channel.Key{}, ctx)
}

func verifyOptions(ctx context.Context, userID string) (Options, error) {
	c, err := started(ctx)
	if err != nil {
		return Options{}, err
	}
	var allowed []protocol.CredentialDescriptor
	if userID != "" {
		if allowed, err = descriptors(ctx, userID); err != nil {
			return Options{}, err
		}
	}
	challenge, err := begin(ctx, verificationKey, "")
	if err != nil {
		return Options{}, err
	}
	return encode(protocol.PublicKeyCredentialRequestOptions{
		Challenge: challenge, Timeout: int(c.Timeout / time.Millisecond), RelyingPartyID: c.RelyingPartyID,
		AllowedCredentials: allowed, UserVerification: protocol.VerificationRequired,
	})
}

// verify checks credential, which must be a passkey of the user with userID unless that is
// "", and returns its user.
func verify[U auth.Authenticatable](ctx context.Context, credential Credential, userID string) (*U, error) {
	c, err := started(ctx)
	if err != nil {
		return nil, err
	}
	assertion, err := protocol.ParseCredentialRequestResponseBytes(credential)
	if err != nil {
		return nil, invalid(badFormat)
	}
	stored, err := take(ctx, verificationKey, verificationExpired)
	if err != nil {
		return nil, err
	}
	var user *U
	var passkey Passkey
	// The row is locked, so that of two logins with one copied passkey the second sees the
	// sign count of the first.
	err = db.Transaction(ctx, func(ctx context.Context) error {
		r, err := lock(ctx, assertion.RawID, userID)
		if errors.Is(err, db.ErrNotFound) {
			return invalid(unknown)
		} else if err != nil {
			return err
		}
		if err := c.check(ctx, assertion, stored.Challenge, &r.Credential); err != nil {
			return err
		}
		if passkey, err = r.used(ctx); err != nil {
			return err
		}
		user, err = auth.FindUser[U](channel.Key{}, ctx, r.UserID)
		if err == nil && user == nil {
			err = invalid(noLogin)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	dispatch(ctx, Verified[U]{User: *user, Passkey: passkey})
	return user, nil
}

// check verifies assertion with the stored credential and updates its sign count.
func (c Config) check(ctx context.Context, assertion *protocol.ParsedCredentialAssertionData, challenge string, stored *record) error {
	if handle := assertion.Response.UserHandle; len(handle) > 0 && subtle.ConstantTimeCompare(handle, []byte(stored.UserHandle)) != 1 {
		return invalid(unusable)
	}
	client := assertion.Response.CollectedClientData
	err := assertion.Verify(challenge, c.RelyingPartyID, "", c.AllowedOrigins, nil, c.AllowedTopOrigins, protocol.TopOriginExplicitVerificationMode,
		namesTop(client), true, true, stored.PublicKey, protocol.SignaturePolicy{})
	data := assertion.Response.AuthenticatorData
	err = consistent(err, data.Flags)
	// Passkeys that sync between devices always count 0.
	if err == nil && data.Counter <= stored.SignCount && (data.Counter != 0 || stored.SignCount != 0) {
		err = errors.New("the sign count did not grow: the passkey may be a copy")
	}
	if err != nil {
		return refused(ctx, err, client, notVerified)
	}
	stored.SignCount = data.Counter
	return nil
}

// attestable reports whether the attestation is one that a browser sends for options that ask
// for none: empty, or the signature of the passkey's own key, which Verify checks. There is no
// certificate in either, and nothing here to trust one with.
func attestable(o protocol.AttestationObject) bool {
	if o.Format == string(protocol.AttestationFormatPacked) {
		_, certified := o.AttStatement["x5c"]
		return !certified
	}
	return o.Format == string(protocol.AttestationFormatNone)
}

// namesTop reports whether the browser says which page is around that of client, so that
// Verify can compare it with Config.AllowedTopOrigins. Without it a frame is refused.
func namesTop(client protocol.CollectedClientData) bool { return client.TopOrigin != "" }

// consistent returns err, or an error for flags that contradict each other.
func consistent(err error, flags protocol.AuthenticatorFlags) error {
	if err == nil && flags.HasBackupState() && !flags.HasBackupEligible() {
		return errors.New("the passkey has a backup but can't have one")
	}
	return err
}

// started returns the configuration for a call that counts for the limit.
func started(ctx context.Context) (Config, error) {
	c, err := module.From(ctx)
	if err != nil {
		return c, err
	}
	if !session.HasSession(ctx) {
		return c, errSession
	}
	return c, c.throttle(ctx)
}

// pending is what the session holds between the two steps.
type pending struct {
	Challenge  string `json:"challenge"`
	UserHandle string `json:"user_handle,omitzero"`
}

var errSession = fmt.Errorf("passkeys: the challenge needs a session that can be changed, which only HTTP has: %w", session.ErrNoSession)

func begin(ctx context.Context, key, handle string) (protocol.URLEncodedBase64, error) {
	challenge, err := protocol.CreateChallenge()
	if err != nil {
		return nil, err
	}
	p := pending{Challenge: challenge.String(), UserHandle: handle}
	session.Put(ctx, key, p)
	if stored, _ := session.Value[pending](ctx, key); stored != p {
		return nil, errSession
	}
	return challenge, nil
}

// take returns what begin stored, once.
func take(ctx context.Context, key, expired string) (pending, error) {
	p, ok := session.Pull[pending](ctx, key)
	if session.Has(ctx, key) {
		return p, errSession
	}
	if !ok {
		return p, invalid(expired)
	}
	return p, nil
}

func encode(options any) (Options, error) {
	raw, err := json.Marshal(options)
	return Options{raw}, err
}

// refused logs why a credential was refused, for the developer, and returns the error for the
// client. The reason never quotes the challenge.
func refused(ctx context.Context, reason error, client protocol.CollectedClientData, message string) error {
	slog.InfoContext(ctx, "passkeys: a credential was refused", "reason", reason, "origin", client.Origin, "top_origin", client.TopOrigin)
	return invalid(message)
}

// invalid is a validation error on credential. Laravel answers those with 422.
func invalid(message string) error {
	err := core.ValidationErrors(core.FieldError{Field: "credential", Message: message})
	if e, ok := errors.AsType[*core.Error](err); ok {
		e.Tag = `http:"status=422"`
	}
	return err
}
