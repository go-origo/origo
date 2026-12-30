package sqlitetest

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"iter"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/aitest"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type leaveKey struct{}

type stockInput struct {
	Item string `json:"item"`
}

var (
	stock = ai.Function("stock", "Say how many there are.", func(ctx context.Context, in stockInput) (string, core.NoErrors) {
		if leave, ok := ctx.Value(leaveKey{}).(context.CancelFunc); ok {
			leave()
		}
		return in.Item + ": 3", nil
	})
	clerk = ai.Agent("clerk").Tools(stock)
)

type chatInput struct {
	User           string `json:"user"`
	ConversationID string `json:"conversation_id"`
	Message        string `json:"message"`
}

type chatOutput struct {
	Reply          string `json:"reply"`
	ConversationID string `json:"conversation_id"`
}

// metered is a scripted model whose steps use 10 tokens in and 1 out.
type metered struct{ *aitest.Model }

func (m metered) Generate(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		for chunk, err := range m.Model.Generate(ctx, req) {
			if chunk.Done != nil {
				step := *chunk.Done
				step.Usage = ai.Usage{InputTokens: 10, OutputTokens: 1}
				chunk.Done = &step
			}
			if !yield(chunk, err) {
				return
			}
		}
	}
}

type aiEnv struct {
	*origotest.Client
	t     *testing.T
	d     *dbtest.DB
	model *aitest.Model
	clock *origotest.Clock
}

func (e *aiEnv) run(f func(context.Context) error) {
	e.t.Helper()
	if err := e.d.Run(f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *aiEnv) chat(user, id, message string) *origotest.Result {
	return e.HTTP("POST /chat", origotest.JSON(chatInput{user, id, message}))
}

func (e *aiEnv) messages(user, id string) (messages []ai.Message) {
	e.t.Helper()
	e.run(func(ctx context.Context) (err error) {
		messages, err = ai.Conversations(ai.OwnerFor(user)).Messages(ctx, id, 0)
		return err
	})
	return messages
}

func texts(messages []ai.Message) string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = string(m.Role) + ":" + m.Text
	}
	return strings.Join(out, "|")
}

// onAI runs f in an app with saved conversations, on each database.
func onAI(t *testing.T, f func(*testing.T, *aiEnv)) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			e := &aiEnv{t: t, clock: origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))}
			opts, d := dbtest.Isolate(t, origo.Options[core.App]{
				Env:    origo.NewEnv(map[string]string{"DATABASE_URL": target.url}),
				Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[db.Config](cfg).Drivers = []db.Driver{target.driver}
				},
				Register: func(a *core.App) {
					a.HTTP("POST /chat").Command(func(ctx context.Context, in chatInput) (chatOutput, core.NoErrors) {
						res, err := clerk.Prompt(in.Message).Conversation(in.ConversationID, ai.OwnerFor(in.User)).Run(ctx)
						if err != nil {
							return chatOutput{}, err
						}
						return chatOutput{res.Text, res.ConversationID}, nil
					})
					a.HTTP("POST /declared").Command(func(ctx context.Context, in chatInput) (chatOutput, core.Err[ai.ConversationNotFound]) {
						_, err := clerk.Prompt(in.Message).Conversation(in.ConversationID, ai.OwnerFor(in.User)).Run(ctx)
						return chatOutput{}, err
					})
					a.HTTP("POST /stream").Stream(func(ctx context.Context, in chatInput, s *core.Stream[ai.Event]) core.NoErrors {
						_, err := clerk.Prompt(in.Message).Conversation(in.ConversationID, ai.OwnerFor(in.User)).StreamTo(ctx, s)
						return err
					})
				},
			})
			opts, e.model = aitest.Isolate(opts)
			configure := opts.Configure
			opts.Configure = func(cfg *origo.Config, env *origo.Env) {
				configure(cfg, env)
				origo.Section[ai.Config](cfg).Provider = metered{e.model}
			}
			e.d, e.Client = d, origotest.New(t, opts, origotest.WithClock(e.clock))
			f(t, e)
		})
	}
}

func onTables(t *testing.T, f func(*testing.T, *aiEnv)) {
	onAI(t, func(t *testing.T, e *aiEnv) {
		e.run(ai.CreateTables)
		f(t, e)
	})
}

func TestAIConversation(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		e.model.Respond(aitest.Call("stock", stockInput{"pens"}), aitest.Text("Three."), aitest.Text("Blue."))
		var first, second chatOutput
		e.chat("ana", "", "  How many pens?\nThanks").OK().Decode(&first)
		if first.Reply != "Three." || first.ConversationID == "" {
			t.Fatalf("first = %+v", first)
		}
		e.clock.Travel(time.Hour)
		e.chat("ana", first.ConversationID, "Which color?").OK().Decode(&second)
		if second != (chatOutput{"Blue.", first.ConversationID}) {
			t.Fatalf("second = %+v", second)
		}
		requests := e.model.Requests()
		got := requests[len(requests)-1].Messages
		if texts(got) != "user:  How many pens?\nThanks|assistant:|tool:|assistant:Three.|user:Which color?" {
			t.Errorf("the model got %s", texts(got))
		}
		if len(got[1].Calls) != 1 || got[1].Calls[0].ID != got[2].Results[0].ID || got[2].Results[0].Content != `"pens: 3"` {
			t.Errorf("the tool = %+v, %+v", got[1], got[2])
		}
		if saved := e.messages("ana", first.ConversationID); !reflect.DeepEqual(saved[:5], got) || len(saved) != 6 {
			t.Errorf("saved %+v\nwant %+v", saved, got)
		}

		e.run(func(ctx context.Context) error {
			page, err := ai.Conversations(ai.OwnerFor("ana")).List(ctx, db.Cursor("", 10))
			if err != nil {
				return err
			}
			if len(page.Data) != 1 {
				t.Fatalf("page = %+v", page)
			}
			c := page.Data[0]
			if c.Title != "How many pens?" || c.Agent != "clerk" || c.UserID != "ana" || !c.UpdatedAt.Equal(e.clock.Now()) || !c.CreatedAt.Equal(e.clock.Now().Add(-time.Hour)) {
				t.Errorf("conversation = %+v", c)
			}
			last, err := ai.Conversations(ai.OwnerFor("ana")).Messages(ctx, c.ID, 2)
			if texts(last) != "user:Which color?|assistant:Blue." {
				t.Errorf("last = %s", texts(last))
			}
			return err
		})
	})
}

func TestAIConversationOfSomeoneElse(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		e.model.Respond(aitest.Text("Hi."))
		var out chatOutput
		e.chat("ana", "", "Hello").OK().Decode(&out)
		for _, id := range []string{out.ConversationID, "00000000-0000-7000-8000-000000000000", "x\x00", "' OR 1=1"} {
			e.chat("bob", id, "What did Ana say?").Status(http.StatusNotFound).Code("conversation_not_found")
			e.run(func(ctx context.Context) error {
				bob := ai.Conversations(ai.OwnerFor("bob"))
				_, find := bob.Find(ctx, id)
				_, messages := bob.Messages(ctx, id, 0)
				if _, ok := errors.AsType[ai.ConversationNotFound](find); !ok {
					t.Errorf("%v is no ai.ConversationNotFound", find)
				}
				for _, err := range []error{find, messages, bob.Delete(ctx, id)} {
					if !errors.Is(err, ai.ErrConversationNotFound) {
						t.Errorf("%q: %v", id, err)
					}
				}
				page, err := bob.List(ctx, db.Cursor("", 10))
				if len(page.Data) != 0 {
					t.Errorf("bob sees %+v", page.Data)
				}
				return err
			})
		}
		// The same answer from a command that declares the error, whose document has it.
		undeclared := e.chat("bob", "x", "Hello").Status(http.StatusNotFound)
		declared := e.HTTP("POST /declared", origotest.JSON(chatInput{"bob", "x", "Hello"})).Status(http.StatusNotFound)
		if string(declared.Body) != string(undeclared.Body) {
			t.Errorf("declared = %s, undeclared = %s", declared.Body, undeclared.Body)
		}
		if doc := string(e.HTTP("GET /openapi.json").OK().Body); strings.Count(doc, "conversation_not_found") == 0 {
			t.Error("the document does not have the declared error")
		}
		e.chat("", "", "Hello").Status(http.StatusInternalServerError) // a guest
		if n := len(e.model.Requests()); n != 1 {
			t.Errorf("the model was asked %d times", n)
		}
		if got := texts(e.messages("ana", out.ConversationID)); got != "user:Hello|assistant:Hi." {
			t.Errorf("saved %s", got)
		}
	})
}

func TestAIConversationWindow(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		e.model.Respond(aitest.Text("1"), aitest.Call("stock", stockInput{"a"}), aitest.Text("2"), aitest.Text("3"), aitest.Text("4"), aitest.Text("5"))
		ana := ai.OwnerFor("ana")
		small := clerk.MaxConversationMessages(3)
		e.run(func(ctx context.Context) error {
			res, err := small.Prompt("one").Conversation("", ana).ConversationTitle("Numbers").Run(ctx)
			if err != nil {
				return err
			}
			id := res.ConversationID
			for i, step := range []struct {
				p    ai.Pending[string]
				want string
			}{
				{small.Prompt("two"), "user:one|assistant:1|user:two|assistant:|tool:|assistant:2"},
				// The last 3 are a call, its result and an answer, without their question.
				{small.Prompt("three"), "user:three|assistant:3"},
				{small.Prompt("four"), "user:three|assistant:3|user:four|assistant:4"},
				{small.Prompt("five").MaxConversationMessages(100), "user:one|assistant:1|user:two|assistant:|tool:|assistant:2|user:three|assistant:3|user:four|assistant:4|user:five|assistant:5"},
			} {
				res, err := step.p.Conversation(id, ana).Run(ctx)
				if err != nil {
					return err
				}
				if got := texts(res.Messages); got != step.want {
					t.Errorf("%d: %s, want %s", i, got, step.want)
				}
			}
			all, err := ai.Conversations(ana).Messages(ctx, id, 0)
			if len(all) != 12 {
				t.Errorf("saved %d messages, want 12", len(all))
			}
			if c, _ := ai.Conversations(ana).Find(ctx, id); c.Title != "Numbers" {
				t.Errorf("title = %q", c.Title)
			}
			return err
		})
	})
}

func TestAIConversationFailedRun(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		ana := ai.OwnerFor("ana")
		e.model.Respond(aitest.Call("stock", stockInput{"pens"}), aitest.Fail(&ai.Error{Detail: "down"}))
		var id string
		e.run(func(ctx context.Context) error {
			res, err := clerk.Prompt("How many?").Conversation("", ana).Run(ctx)
			if !errors.Is(err, ai.ErrProvider) || res == nil {
				t.Fatalf("res = %v, err = %v", res, err)
			}
			id = res.ConversationID
			return nil
		})
		if got := texts(e.messages("ana", id)); got != "user:How many?|assistant:|tool:" {
			t.Errorf("saved %s", got)
		}
		// The client leaves while the tool runs: what it did is saved.
		e.model.Respond(aitest.Call("stock", stockInput{"ink"}))
		e.run(func(ctx context.Context) error {
			left, leave := context.WithCancel(ctx)
			defer leave()
			_, err := clerk.Prompt("And ink?").Conversation(id, ana).Run(context.WithValue(left, leaveKey{}, leave))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			return nil
		})
		saved := e.messages("ana", id)
		if texts(saved) != "user:How many?|assistant:|tool:|user:And ink?|assistant:|tool:" || !strings.Contains(saved[5].Results[0].Content, "ink") {
			t.Errorf("saved %+v", saved)
		}
	})
}

func TestAIConversationDeletedDuringRun(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		ana := ai.OwnerFor("ana")
		e.run(func(ctx context.Context) error {
			e.model.Respond(aitest.Text("Hi."))
			res, err := clerk.Prompt("Hello").Conversation("", ana).Run(ctx)
			if err != nil {
				return err
			}
			e.model.Respond(aitest.Call("stock", stockInput{"a"}))
			_, err = clerk.Prompt("Again").Conversation(res.ConversationID, ana).
				Run(context.WithValue(ctx, leaveKey{}, context.CancelFunc(func() {
					if err := ai.Conversations(ana).Delete(ctx, res.ConversationID); err != nil {
						t.Error(err)
					}
				})))
			if !errors.Is(err, ai.ErrConversationNotFound) {
				t.Errorf("err = %v", err)
			}
			if n, err := db.Table("agent_conversation_messages").Count(ctx); n != 0 || err != nil {
				t.Errorf("%d messages left, %v", n, err)
			}
			return nil
		})
	})
}

func TestAIConversationStream(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		e.model.Respond(aitest.Text("Hi."))
		body := e.HTTP("POST /stream", origotest.JSON(chatInput{User: "ana", Message: "Hello"})).OK().Body
		var id string
		e.run(func(ctx context.Context) error {
			c, err := model.Query[ai.Conversation]().First(ctx)
			id = c.ID
			return err
		})
		start, _, _ := strings.Cut(string(body), "text_delta")
		if !strings.Contains(start, `"type":"stream_start","conversation_id":"`+id+`"`) {
			t.Errorf("body = %s", body)
		}
	})
}

func TestAIConversationRows(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		ana := ai.OwnerFor(7)
		e.run(func(ctx context.Context) error {
			// The first message has what a text column of PostgreSQL refuses.
			native := jsontext.Value(`{"b":1.0,"a":"é"}`)
			e.model.Respond(aitest.Text("Hi."))
			res, err := ai.Prompt(strings.Repeat("è", 100)).Messages(ai.UserMessage("a\x00\xff"), ai.Message{Role: ai.RoleAssistant, Native: native, NativeTo: "x"}).
				Conversation("", ana).Meta("from", "slack").Meta("team", 3).Run(ctx)
			if err != nil {
				return err
			}
			messages, err := ai.Conversations(ana).Messages(ctx, res.ConversationID, 0)
			if err != nil {
				return err
			}
			if len(messages) != 4 || messages[0].Text != "a\x00\uFFFD" || string(messages[1].Native) != string(native) {
				t.Errorf("messages = %+v", messages)
			}
			if c, _ := ai.Conversations(ana).Find(ctx, res.ConversationID); c.Title != strings.Repeat("è", 80) || c.UserID != "7" {
				t.Errorf("conversation = %+v", c)
			}
			metas, err := db.Pluck[string](ctx, db.Table("agent_conversation_messages").Where(db.Eq("role", "assistant")), "meta")
			if len(metas) != 2 || !strings.Contains(metas[0], `"from":"slack"`) || !strings.Contains(metas[0], `"team":3`) {
				t.Errorf("metas = %v", metas)
			}
			return err
		})
	})
}

type verdict struct {
	Score int `json:"score" validate:"min=1,max=5"`
}

func TestAIConversationWithOutput(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		ana := ai.OwnerFor("ana")
		rate := clerk.Output[verdict]()
		e.run(func(ctx context.Context) error {
			e.model.Respond(aitest.Structured(verdict{9}), aitest.Call("stock", stockInput{"a"}), aitest.Structured(verdict{4}))
			res, err := rate.Prompt("Rate it").Conversation("", ana).Run(ctx)
			if err != nil {
				return err
			}
			messages, err := ai.Conversations(ana).Messages(ctx, res.ConversationID, 0)
			if got := texts(messages); got != `user:Rate it|assistant:|tool:|assistant:{"score":4}` {
				t.Errorf("saved %s", got)
			}
			if err != nil {
				return err
			}
			used, err := db.Sum[int64](ctx, db.Table("agent_conversation_messages"), "input_tokens")
			if err != nil || used == nil || *used != int64(res.Usage.InputTokens) || *used != 30 {
				t.Errorf("used %v, want %d: %v", used, res.Usage.InputTokens, err)
			}

			// Two bad answers: the prompt stays, as in any failed run.
			e.model.Respond(aitest.Structured(verdict{9}), aitest.Structured(verdict{8}))
			if _, err = rate.Prompt("Again").Conversation(res.ConversationID, ana).Run(ctx); !errors.Is(err, ai.ErrInvalidOutput) {
				t.Errorf("err = %v", err)
			}
			messages, err = ai.Conversations(ana).Messages(ctx, res.ConversationID, 1)
			if got := texts(messages); got != "user:Again" {
				t.Errorf("last = %s", got)
			}
			if _, err := ai.Conversations(ana).Messages(ctx, res.ConversationID, -1); err == nil {
				t.Error("Messages(-1) succeeded")
			}
			return err
		})
	})
}

func TestAIDropTables(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		e.model.Respond(aitest.Text("Hi."))
		e.chat("ana", "", "Hello").OK()
		e.run(func(ctx context.Context) error {
			if err := db.Transaction(ctx, ai.DropTables); err != nil {
				return err
			}
			if err := ai.DropTables(ctx); err == nil || strings.Contains(err.Error(), "25P02") {
				t.Errorf("dropping them again: %v", err)
			}
			return ai.CreateTables(ctx)
		})
	})
}

func TestAIPruneConversations(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		e.model.Respond(aitest.Text("1"), aitest.Text("2"))
		var old, recent chatOutput
		e.chat("ana", "", "old").OK().Decode(&old)
		e.clock.Travel(48 * time.Hour)
		e.chat("bob", "", "recent").OK().Decode(&recent)
		e.run(func(ctx context.Context) error {
			if _, err := ai.PruneConversations(ctx, 0); err == nil {
				t.Error("PruneConversations(0) succeeded")
			}
			n, err := ai.PruneConversations(ctx, 24*time.Hour)
			if n != 1 {
				t.Errorf("pruned %d", n)
			}
			left, countErr := db.Table("agent_conversation_messages").Count(ctx)
			if left != 2 {
				t.Errorf("%d messages left", left)
			}
			return errors.Join(err, countErr)
		})
		e.messages("bob", recent.ConversationID)
	})
}

func TestAIConversationWithoutTables(t *testing.T) {
	onAI(t, func(t *testing.T, e *aiEnv) {
		e.run(func(ctx context.Context) error {
			_, err := clerk.Prompt("Hello").Conversation("", ai.OwnerFor("ana")).Run(ctx)
			if err == nil || !strings.Contains(err.Error(), "ai.CreateTables") {
				t.Errorf("err = %v", err)
			}
			return nil
		})
		aitest.AssertNothingPrompted(t, e.model)
	})
}

func TestAIConversationRunsAtOnce(t *testing.T) {
	onTables(t, func(t *testing.T, e *aiEnv) {
		const runs = 8
		ana := ai.OwnerFor("ana")
		e.model.Respond(aitest.Text("Hi."))
		var out chatOutput
		e.chat("ana", "", "Hello").OK().Decode(&out)
		for range runs {
			e.model.Respond(aitest.Call("stock", stockInput{"a"}))
		}
		for range runs {
			e.model.Respond(aitest.Text("Three."))
		}
		e.run(func(ctx context.Context) error {
			var wg sync.WaitGroup
			for range runs {
				wg.Go(func() {
					if _, err := clerk.Prompt("How many?").Conversation(out.ConversationID, ana).Run(ctx); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			return nil
		})
		saved := e.messages("ana", out.ConversationID)
		if len(saved) != 2+runs+2*runs+runs {
			t.Errorf("saved %d messages", len(saved))
		}
		for i, m := range saved {
			if len(m.Calls) > 0 && saved[i+1].Role != ai.RoleTool {
				t.Errorf("message %d: a call without its result: %s", i, texts(saved))
			}
		}
	})
}
