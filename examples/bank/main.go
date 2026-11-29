package main

import (
	"log"
	"log/slog"
	"os"
	"time"

	"example.com/bank/accounts"
	"example.com/bank/admin"
	"example.com/bank/app"
	"example.com/bank/auth"
	"example.com/bank/consents"
	"example.com/bank/session"
	"example.com/bank/store"
	"example.com/bank/transfers"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func newApp(db *store.DB) *app.App {
	a := gowuwu.NewApp[app.App](
		web.Config{Addr: ":8080", Title: "Bank", Version: "1.0.0"},
		session.Config{Find: db.CustomerBySession},
	)
	a.Use(audit)

	signin := auth.New(db)
	a.Add(signin.Login).Post("/login").CLI().MCP()
	a.Add(signin.Logout).Post("/logout").SignedIn().CLI().MCP()
	a.Add(signin.Me).Get("/me").SignedIn().CLI().MCP(mcp.ReadOnly)

	acc := accounts.New(db)
	g := a.Group().Path("/accounts").SignedIn()
	g.Add(acc.List).Get("").CLI().MCP(mcp.ReadOnly)
	g.Add(acc.Open).Post("").CLI().MCP()

	one := g.Group().Path("/{id}")
	one.Add(acc.Get).Get("").CLI().MCP(mcp.ReadOnly)
	one.Add(acc.History).Get("/transactions").CLI().MCP(mcp.ReadOnly)
	one.Add(acc.Statement).Get("/statement").CLI()
	one.Add(acc.Watch).Get("/events").CLI()
	one.Add(acc.Close).Delete("").Confirm("Close account {id}?").CLI().MCP(mcp.Destructive)

	tr := transfers.New(db)
	a.Add(tr.Send).Post("/transfers").SignedIn().Timeout(10 * time.Second).
		Confirm("Send {amount} to {to}?").CLI().MCP()

	a.Add(consents.New(db, "https://bank.example").Callback).Get("/consents/callback")

	adm := admin.New(db)
	ops := a.Group().Path("/admin").Role("admin")
	ops.Add(adm.Freeze).Post("/accounts/{id}/freeze").Confirm("Freeze account {id}?").CLI()
	ops.Add(adm.Approve).Post("/transfers/{id}/approve").CLI()

	a.Mount("POST /mcp", a.MCPHandler())
	return a
}

func audit(g *gowuwu.Group) {
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			err := next(c)
			slog.Info("audit", "command", cmd.Name, "channel", c.Channel(), "err", err)
			return err
		})
		return nil
	})
}

func main() {
	db, err := store.Open(os.Getenv("BANK_DB"))
	if err != nil {
		log.Fatal(err)
	}
	newApp(db).Run()
}
