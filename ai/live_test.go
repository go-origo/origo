package ai_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/anthropic"
	"github.com/go-origo/origo/ai/gemini"
	"github.com/go-origo/origo/ai/openai"
	"github.com/go-origo/origo/core"
	origotest "github.com/go-origo/origo/testing"
)

// TestLive asks a real model, for each driver whose AI_URL and AI_MODEL are in
// ORIGO_TEST_<DRIVER>_URL and ORIGO_TEST_<DRIVER>_MODEL, such as
// ORIGO_TEST_OPENAI_COMPATIBLE_URL=http://localhost:11434/v1.
func TestLive(t *testing.T) {
	for _, d := range []ai.Driver{anthropic.Driver, gemini.Driver, openai.Driver, openai.OpenCode, openai.Compatible} {
		t.Run(d.Name, func(t *testing.T) {
			prefix := "ORIGO_TEST_" + strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
			url := os.Getenv(prefix + "_URL")
			if url == "" {
				t.Skip(prefix + "_URL is not set")
			}
			o := options()
			o.Env = origo.NewEnv(map[string]string{"AI_DRIVER": d.Name, "AI_URL": url, "AI_MODEL": os.Getenv(prefix + "_MODEL")})
			o.Configure = func(cfg *origo.Config, _ *origo.Env) { origo.Section[ai.Config](cfg).Drivers = []ai.Driver{d} }
			routes := o.Routes
			o.Routes = func(a *core.App) {
				routes(a)
				a.HTTP("POST /live").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					agent := ai.Agent("live").Instructions("Always look orders up with the tool. Be brief.").Tools(lookupOrder)
					res, err := agent.Prompt("Who owns order 7?").Run(ctx)
					if err != nil {
						t.Error(err)
						return core.NoOutput{}, nil
					}
					t.Logf("%d steps, %+v: %s", res.Steps, res.Usage, res.Text)
					if res.Steps < 2 || !strings.Contains(strings.ToLower(res.Text), "ana") || res.Usage.OutputTokens == 0 {
						t.Errorf("response = %+v", res)
					}
					res, err = agent.Prompt("And who owns order 8?").Messages(res.Messages...).Run(ctx)
					if err != nil {
						t.Error(err)
						return core.NoOutput{}, nil
					}
					t.Logf("%d steps: %s", res.Steps, res.Text)
					out, err := ai.Prompt("I was charged twice, please fix it today!").Instructions("Classify the ticket. Priority 5 is the most urgent.").Output[triage]().Run(ctx)
					if err != nil {
						t.Error(err)
						return core.NoOutput{}, nil
					}
					t.Logf("%+v", out.Output)
					if out.Output.Category != "billing" {
						t.Errorf("output = %+v", out.Output)
					}
					return core.NoOutput{}, nil
				})
			}
			origotest.New(t, o).HTTP("POST /live", origotest.Header("X-User", "ana")).OK()
		})
	}
}
