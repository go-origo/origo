package mail_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
)

// probe is a driver whose Deploy always warns.
func probe(name string) mail.Driver {
	return mail.Driver{
		Name:   name,
		Open:   func(string) (mail.Transport, error) { return mailtest.New(), nil },
		Deploy: func(string) []string { return []string{"careful"} },
	}
}

func checkDeploy(vars map[string]string) (int, string) {
	var out, errOut bytes.Buffer
	_, code := origo.Builtin(origo.Options[core.App]{
		Env: origo.NewEnv(vars),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).Drivers = []mail.Driver{probe("api"), probe("other")}
		},
	}, []string{"deploy:check"}, &out, &errOut)
	return code, out.String() + errOut.String()
}

func TestURLChoosesDriver(t *testing.T) {
	for _, tc := range []struct {
		name, driver, url string
		uses              string // what deploy:check shows, for a valid configuration
		want              string // what the output holds besides
	}{
		{"neither", "", "", "log", "MAIL_DRIVER uses the log driver"},
		{"smtp", "", "smtp://user:secret@localhost:1025?tls=none", "smtp (localhost:1025)", "MAIL_URL disables SMTP TLS"},
		{"smtps", "", "SMTPS://user:secret@smtp.example.com", "smtps (smtp.example.com:465)", ""},
		{"listed driver", "", "api://secret", "api", "MAIL_URL: careful"},
		{"scheme in capitals", "", "API://secret", "api", ""},
		{"both agree", "api", "api://secret", "api", "MAIL_DRIVER: careful"},
		{"a scheme of the driver's own", "api", "https://secret", "api", ""},
		{"log ignores the URL", "log", "api://secret", "log", "uses the log driver"},
		{"driver without a URL", "api", "", "", `driver "api" requires a URL`},
		{"another driver's URL", "api", "other://secret", "", `driver is "api" but the scheme of the URL is that of driver "other"`},
		{"smtp with another driver's URL", "smtp", "api://secret", "", `driver is "smtp"`},
		{"driver not listed", "", "resend://secret", "", `no driver for the URL scheme "resend" (available: smtp, smtps, api, other; import it in bootstrap: _ "github.com/go-origo/origo/mail/resend")`},
		{"log is no scheme", "", "log://secret", "", `no driver for the URL scheme "log" (available: smtp, smtps, api, other;`},
		{"URL as the driver", "api://secret", "", "", "the driver is a URL: set it as"},
		{"URL as the driver and as the URL", "api://secret", "api://secret", "", "the driver is a URL: set it as"},
		{"unknown driver", "carrier", "", "", `unknown driver "carrier" (available: log, smtp, failover, api, other;`},
		{"no scheme", "", "user:secret@smtp.example.com:587", "", "the URL does not start with the name of its driver"},
		{"no scheme before the slashes", "", "secret pass://x", "", "the URL does not start with the name of its driver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{}
			if tc.driver != "" {
				vars["MAIL_DRIVER"] = tc.driver
			}
			if tc.url != "" {
				vars["MAIL_URL"] = tc.url
			}
			code, out := checkDeploy(vars)
			if (code == 0) != (tc.uses != "") || strings.Contains(out, "secret") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			if tc.uses != "" && !strings.Contains(out, "info deploy-uses: mail: "+tc.uses+"\n") {
				t.Errorf("does not show %q:\n%s", tc.uses, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("no %q in:\n%s", tc.want, out)
			}
			// A named mailer follows the same rules, except that it has no default.
			named := map[string]string{"MAIL_MAILERS": "backup"}
			for k, v := range vars {
				named[strings.Replace(k, "MAIL_", "MAIL_BACKUP_", 1)] = v
			}
			code, out = checkDeploy(named)
			want := strings.ReplaceAll(tc.want, "MAIL_", "MAIL_BACKUP_")
			if tc.name == "neither" {
				tc.uses, want = "", "mailer backup: neither a driver nor a URL is set"
			}
			if (code == 0) != (tc.uses != "") || strings.Contains(out, "secret") || !strings.Contains(out, want) {
				t.Errorf("named mailer: exit %d, want %q:\n%s", code, want, out)
			}
		})
	}
}

// The driver that the URL chooses is the one that sends.
func TestURLChoosesMailer(t *testing.T) {
	sent, backup := mailtest.New(), mailtest.New()
	opens := func(name string, f *mailtest.Fake) mail.Driver {
		return mail.Driver{Name: name, Open: func(string) (mail.Transport, error) { return f, nil }}
	}
	err := run(t, func(c *mail.Config) {
		c.URL = "api://key"
		c.Mailers = map[string]mail.MailerConfig{"backup": {URL: "other://key"}}
		c.Drivers = []mail.Driver{opens("api", sent), opens("other", backup)}
	}, func(ctx context.Context) {
		for _, p := range []mail.Pending{{}, mail.Use("backup")} {
			if err := p.Send(ctx, valid()); err != nil {
				t.Error(err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	mailtest.AssertSentCount(t, sent, 1)
	mailtest.AssertSentCount(t, backup, 1)
}
