package auth

import (
	"context"
	"log/slog"
	"time"

	"github.com/go-origo/origo/core"
)

// The events. This package dispatches all but Registered to the listeners of the app;
// an error of a listener is logged and does not stop the login. Name one with Event:
//
//	a.On(auth.Event[auth.LoggedIn[models.User]]()).Command(listeners.RecordLogin)
//
// Their JSON leaves the user out, so a listener on a queue gets an empty one.
type (
	// Registered is for the app to dispatch after it creates an account:
	//
	//	err := auth.Event[auth.Registered[models.User]]().Dispatch(ctx, auth.Registered[models.User]{User: user})
	Registered[U any] struct {
		User U `json:"-"`
	}
	// LoginThrottled is dispatched when AttemptThrottled refuses an attempt.
	LoginThrottled struct {
		Login      string        `json:"login"`
		IP         string        `json:"ip"`
		RetryAfter time.Duration `json:"retry_after"`
	}
	// AttemptingLogin is dispatched before Attempt or AttemptThrottled check the
	// credentials.
	AttemptingLogin struct {
		Login    string `json:"login"`
		Remember bool   `json:"remember"`
	}
	// CredentialsValidated is dispatched when Attempt, AttemptThrottled or Validate
	// accept the credentials, before the login.
	CredentialsValidated[U any] struct {
		User U `json:"-"`
	}
	// LoginFailed is dispatched when Attempt or AttemptThrottled refuse the credentials.
	// User is nil when no account has the login.
	LoginFailed[U any] struct {
		User  *U     `json:"-"`
		Login string `json:"login"`
	}
	// LoggedIn is dispatched when a user logs in, also by the remember cookie.
	LoggedIn[U any] struct {
		User     U    `json:"-"`
		Remember bool `json:"remember"`
	}
	// UserAuthenticated is dispatched when a call finds its user in the session, and
	// after Attempt, AttemptThrottled or Login. A login by the remember cookie dispatches
	// only LoggedIn.
	UserAuthenticated[U any] struct {
		User U `json:"-"`
	}
	// LoggedOut is dispatched by Logout.
	LoggedOut[U any] struct {
		User U `json:"-"`
	}
	// CurrentDeviceLoggedOut is dispatched by LogoutCurrentDevice, and when a session
	// ends because the password changed: with the cookie driver, on each request that still
	// brings it.
	CurrentDeviceLoggedOut[U any] struct {
		User U `json:"-"`
	}
	// OtherDevicesLoggedOut is dispatched by UpdatePassword.
	OtherDevicesLoggedOut[U any] struct {
		User U `json:"-"`
	}
	// PasswordResetRequested is dispatched when SendPasswordReset delivered a token.
	PasswordResetRequested[U any] struct {
		User U `json:"-"`
	}
	// PasswordResetThrottled is dispatched when SendPasswordReset sends nothing to a user
	// who got a token too recently. Login is the email address of the request.
	PasswordResetThrottled struct {
		Login      string        `json:"login"`
		IP         string        `json:"ip"`
		RetryAfter time.Duration `json:"retry_after"`
	}
	// PasswordReset is dispatched by ResetPassword.
	PasswordReset[U any] struct {
		User U `json:"-"`
	}
	// EmailVerificationSent is dispatched when SendEmailVerification delivered a token.
	EmailVerificationSent[U any] struct {
		User U `json:"-"`
	}
	// EmailVerificationThrottled is dispatched when SendEmailVerification refuses a user
	// who asked too recently.
	EmailVerificationThrottled struct {
		UserID     string        `json:"user_id"`
		Email      string        `json:"email"`
		IP         string        `json:"ip"`
		RetryAfter time.Duration `json:"retry_after"`
	}
	// EmailVerified is dispatched by VerifyEmail when a user's email address becomes
	// verified.
	EmailVerified[U any] struct {
		User U `json:"-"`
	}
)

type event interface{ eventName() string }

func (Registered[U]) eventName() string             { return "auth.registered" }
func (LoginThrottled) eventName() string            { return "auth.login_throttled" }
func (AttemptingLogin) eventName() string           { return "auth.attempting_login" }
func (CredentialsValidated[U]) eventName() string   { return "auth.credentials_validated" }
func (LoginFailed[U]) eventName() string            { return "auth.login_failed" }
func (LoggedIn[U]) eventName() string               { return "auth.logged_in" }
func (UserAuthenticated[U]) eventName() string      { return "auth.user_authenticated" }
func (LoggedOut[U]) eventName() string              { return "auth.logged_out" }
func (CurrentDeviceLoggedOut[U]) eventName() string { return "auth.current_device_logged_out" }
func (OtherDevicesLoggedOut[U]) eventName() string  { return "auth.other_devices_logged_out" }
func (PasswordResetRequested[U]) eventName() string { return "auth.password_reset_requested" }
func (PasswordResetThrottled) eventName() string    { return "auth.password_reset_throttled" }
func (PasswordReset[U]) eventName() string          { return "auth.password_reset" }
func (EmailVerificationSent[U]) eventName() string  { return "auth.email_verification_sent" }
func (EmailVerificationThrottled) eventName() string {
	return "auth.email_verification_throttled"
}
func (EmailVerified[U]) eventName() string { return "auth.email_verified" }

// Event returns the origo event whose payload is E, one of the types above.
func Event[E event]() core.Event[E] {
	var e E
	return core.Event[E](e.eventName())
}

func dispatch[E event](ctx context.Context, e E) {
	if err := Event[E]().Dispatch(ctx, e); err != nil {
		slog.ErrorContext(ctx, "auth: a listener failed", "event", e.eventName(), "error", err)
	}
}
