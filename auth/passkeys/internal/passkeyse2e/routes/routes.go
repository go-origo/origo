// Package routes registers the commands of the app.
package routes

import (
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/account"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/app"
)

// Register registers every command. The passkeys have the routes of laravel/passkeys.
func Register(a *app.App) {
	a.HTTP("GET /me").Command(account.Me)

	a.Public().HTTP("GET /passkeys/login/options").Command(account.PasskeyLoginOptions)
	a.Public().HTTP("POST /passkeys/login").Command(account.PasskeyLogin)
	a.HTTP("GET /passkeys/confirm/options").Command(account.PasskeyConfirmOptions)
	a.HTTP("POST /passkeys/confirm").Command(account.PasskeyConfirm)

	a.HTTP("GET /user/passkeys").Command(account.Passkeys)
	secure := a.RequirePassword().Branch()
	secure.HTTP("GET /user/passkeys/options").Command(account.PasskeyOptions)
	secure.HTTP("POST /user/passkeys").Command(account.AddPasskey)
	secure.HTTP("DELETE /user/passkeys/{id}").Command(account.DeletePasskey)
}
