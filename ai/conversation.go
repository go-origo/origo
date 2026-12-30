package ai

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/channel"
)

// DefaultMaxConversationMessages is how many of its last messages a run of a saved
// conversation sends to the model, unless MaxConversationMessages says otherwise.
const DefaultMaxConversationMessages = 100

const (
	conversationsTable = "agent_conversations"
	messagesTable      = "agent_conversation_messages"

	maxTitle = 80
	// saveTimeout bounds each write, which goes on when the client has left.
	saveTimeout = 10 * time.Second
)

// ErrConversationNotFound is returned for a conversation that does not exist or belongs to
// someone else. Clients see 404 on HTTP, with the code conversation_not_found, whether or not
// the command declares ConversationNotFound.
var ErrConversationNotFound error = conversationNotFound{}

// ConversationNotFound is ErrConversationNotFound for the errors that a command declares, so
// that its OpenAPI document and generated clients have it:
//
//	func Chat(ctx context.Context, in ChatInput) (ChatOutput, core.Err[ai.ConversationNotFound])
type ConversationNotFound struct {
	core.NotFound[ConversationNotFound] `message:"The conversation does not exist."`
}

// publicNotFound is what clients see from a command that does not declare it.
var publicNotFound = core.ChannelError(channel.Key{}, core.CategoryNotFound,
	"conversation_not_found", "The conversation does not exist.")

type conversationNotFound struct{}

func (conversationNotFound) Error() string { return "ai: the conversation does not exist" }

func (conversationNotFound) Unwrap() []error { return []error{publicNotFound, ConversationNotFound{}} }

// errNoTables is a mistake in the app, which clients see as an internal error.
var errNoTables = errors.New("ai: the tables of the conversations do not exist: add ai.CreateTables to the migrations and run them")

// Owner is who a saved conversation belongs to: the user model of origo/auth, or OwnerFor.
type Owner interface {
	// AuthIdentifier returns the user's ID as text.
	AuthIdentifier() string
}

type ownerID string

func (o ownerID) AuthIdentifier() string { return string(o) }

// OwnerFor returns the owner with this ID, for a conversation that is not of a user model. An
// ID that is zero, as that of a guest, is no owner, and the run fails.
func OwnerFor[ID ~string | ~int | ~int32 | ~int64 | ~uint | ~uint32 | ~uint64](id ID) Owner {
	if reflect.ValueOf(id).IsZero() {
		return ownerID("")
	}
	return ownerID(fmt.Sprint(id))
}

func ownerOf(o Owner) (string, error) {
	if v := reflect.ValueOf(o); v.IsValid() && (v.Kind() != reflect.Pointer || !v.IsNil()) {
		if id := o.AuthIdentifier(); id != "" {
			return id, nil
		}
	}
	return "", errors.New("ai: the conversation has no owner: pass the logged-in user, or ai.OwnerFor an ID")
}

// conversation is what a Pending knows of the conversation it is part of.
type conversation struct {
	on        bool
	id, title string
	owner     Owner
	meta      map[string]any
}

// Conversation saves the run in a conversation of owner, in the app's database. An empty id
// starts a new one, whose ID is Response.ConversationID, and another one goes on with it:
//
//	res, err := agent.Prompt(in.Message).Conversation(in.ConversationID, in.User).Run(ctx)
//	// res.ConversationID, for the client to send with the next message
//
// The model gets the last messages, MaxConversationMessages of them. An id can come from a
// client: that of someone else's conversation fails with ErrConversationNotFound.
//
// The prompt is saved before the model is asked, and each answer, with the results of its
// tools, as soon as it is there. What a failed run did is in the conversation too, except an
// answer that is no valid Output, which nobody got. The writes
// join the transaction of ctx, so don't run an agent in one: it would stay open while the
// model writes.
//
// Create the tables in a migration:
//
//	migrate.Migration{Name: "2026_01_02_150405_create_ai_tables", Run: ai.CreateTables}
func (p Pending[T]) Conversation(id string, owner Owner) Pending[T] {
	p.conv.on, p.conv.id, p.conv.owner = true, id, owner
	return p
}

// ConversationTitle names the conversation, if this run starts it. The default is the first
// line of the prompt, cut at 80 characters.
func (p Pending[T]) ConversationTitle(title string) Pending[T] {
	p.conv.title = title
	return p
}

// Meta saves a value with the messages that this run adds to its Conversation, such as where
// they came from. The model does not see it. The value must encode as JSON.
func (p Pending[T]) Meta(key string, value any) Pending[T] {
	meta := map[string]any{key: value}
	for k, v := range p.conv.meta {
		if k != key {
			meta[k] = v
		}
	}
	p.conv.meta = meta
	return p
}

// MaxConversationMessages limits how many of its last messages a run of a saved conversation
// sends to the model. It starts from the first message of the user among them, so that no
// answer is without its question. Values below 1 select DefaultMaxConversationMessages. The
// older ones stay in the database.
func (d Definition[T]) MaxConversationMessages(n int) Definition[T] {
	d.o.maxMessages = n
	return d
}

// MaxConversationMessages limits what the model gets, in place of the agent's.
func (p Pending[T]) MaxConversationMessages(n int) Pending[T] {
	p.o.maxMessages = n
	return p
}

// Conversation is a saved conversation: a model of origo/database, for the app's own queries.
type Conversation struct {
	ID        string    `json:"id"`
	UserID    string    `json:"-"`
	Agent     string    `json:"agent"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is when the last message was saved.
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns "agent_conversations".
func (Conversation) TableName() string { return conversationsTable }

// CreateTables creates the tables of the conversations in a migration:
// agent_conversations and agent_conversation_messages.
func CreateTables(ctx context.Context) error {
	err := schema.Create(ctx, conversationsTable, func(t *schema.Blueprint) {
		t.Text("id").Unique()
		t.Text("user_id")
		t.Text("agent")
		t.Text("title")
		t.Timestamps()
		t.Index("user_id", "updated_at", "id")
		t.Index("updated_at")
	})
	if err != nil {
		return err
	}
	return schema.Create(ctx, messagesTable, func(t *schema.Blueprint) {
		t.ID()
		t.Text("conversation_id").References(conversationsTable, "id").CascadeOnDelete()
		t.Text("agent")
		t.Text("role")
		t.Text("content")
		// Text and not JSON: the provider gets back what it signed, as it wrote it.
		t.Text("message")
		t.Text("meta").Nullable()
		t.BigInteger("input_tokens").Default(0)
		t.BigInteger("output_tokens").Default(0)
		t.Timestamp("created_at")
		t.Index("conversation_id", "id")
	})
}

// DropTables drops the tables of the conversations in a migration.
func DropTables(ctx context.Context) error {
	if err := schema.Drop(ctx, messagesTable); err != nil {
		return err
	}
	return schema.Drop(ctx, conversationsTable)
}

// storage selects the default connection, and keeps its transaction.
func storage(ctx context.Context) context.Context { return db.Connection(ctx, "") }

// noTables returns errNoTables for the error of a missing table, and err for others.
func noTables(err error) error {
	e, ok := errors.AsType[*db.Error](err)
	if !ok {
		return err
	}
	missing := e.SQLState == "42P01"
	for _, cause := range e.Unwrap() { // SQLite has no code of its own for it
		missing = missing || strings.Contains(cause.Error(), "no such table: agent_conversation")
	}
	if missing {
		return errNoTables
	}
	return err
}

// ConversationStore is the saved conversations of one owner. No method reaches those of
// another, so IDs can come from a client. For those of everyone, query the model Conversation.
type ConversationStore struct{ owner Owner }

// Conversations returns the saved conversations of owner:
//
//	page, err := ai.Conversations(in.User).List(ctx, db.Cursor(in.Cursor, 20))
func Conversations(owner Owner) ConversationStore { return ConversationStore{owner} }

func (c ConversationStore) query() (model.Builder[Conversation], error) {
	owner, err := ownerOf(c.owner)
	return model.Query[Conversation]().Where(db.Eq("user_id", owner)), err
}

// one returns a query of the conversation with this ID, or ErrConversationNotFound for what
// is no ID, which PostgreSQL may refuse as text.
func (c ConversationStore) one(id string) (model.Builder[Conversation], error) {
	q, err := c.query()
	if err == nil {
		if _, invalid := uuid.Parse(id); invalid != nil {
			err = ErrConversationNotFound
		}
	}
	return q.Where(db.Eq("id", id)), err
}

// List returns a page of the conversations, the last one used first.
func (c ConversationStore) List(ctx context.Context, page db.CursorRequest) (db.CursorPaginator[Conversation], error) {
	q, err := c.query()
	if err != nil {
		return db.CursorPaginator[Conversation]{}, err
	}
	out, err := q.OrderByDesc("updated_at").OrderByDesc("id").CursorPaginate(storage(ctx), page)
	return out, noTables(err)
}

// Find returns the conversation with this ID, or ErrConversationNotFound.
func (c ConversationStore) Find(ctx context.Context, id string) (Conversation, error) {
	q, err := c.one(id)
	if err != nil {
		return Conversation{}, err
	}
	found, err := q.First(storage(ctx))
	if errors.Is(err, db.ErrNotFound) {
		return Conversation{}, ErrConversationNotFound
	}
	return found, noTables(err)
}

// Messages returns the last limit messages of a conversation, or all of them if limit is 0,
// in the order they were written. They hold the inputs and results of the tools, and the
// reasoning of the model: choose what a client gets.
func (c ConversationStore) Messages(ctx context.Context, id string, limit int) ([]Message, error) {
	if limit < 0 {
		return nil, errors.New("ai: Messages needs a limit of 0 or more")
	}
	if _, err := c.Find(ctx, id); err != nil {
		return nil, err
	}
	q := db.Table(messagesTable).Select("message").Where(db.Eq("conversation_id", id)).OrderByDesc("id")
	if limit > 0 {
		q = q.Limit(limit)
	}
	var rows []struct{ Message string }
	if err := q.Get(storage(ctx), &rows); err != nil {
		return nil, noTables(err)
	}
	messages := make([]Message, len(rows))
	for i, r := range rows { // the last one first
		if err := channel.UnmarshalJSON([]byte(r.Message), &messages[len(rows)-1-i], anyUTF8); err != nil {
			return nil, fmt.Errorf("ai: decode a saved message: %w", err)
		}
	}
	return messages, nil
}

// Delete deletes a conversation with its messages, or returns ErrConversationNotFound.
func (c ConversationStore) Delete(ctx context.Context, id string) error {
	q, err := c.one(id)
	if err != nil {
		return err
	}
	n, err := q.Delete(storage(ctx))
	if err == nil && n == 0 {
		return ErrConversationNotFound
	}
	return noTables(err)
}

// PruneConversations deletes the conversations of every owner that nobody wrote in for age,
// with their messages, and returns how many. Run it now and then, such as from a daily cron
// job.
func PruneConversations(ctx context.Context, age time.Duration) (int64, error) {
	if age <= 0 {
		return 0, errors.New("ai: PruneConversations needs a positive age")
	}
	n, err := model.Query[Conversation]().Where(db.LT("updated_at", core.Now(ctx).Add(-age).UTC())).Delete(storage(ctx))
	return n, noTables(err)
}

// anyUTF8 replaces invalid UTF-8, which a tool may return, in place of failing the run.
var anyUTF8 = jsontext.AllowInvalidUTF8(true)

// record saves a run as it goes. A nil one saves nothing.
type record struct {
	conversation
	owner, agent string
	meta         *string
	isNew        bool
	// saved is how many of the messages of the run are in the database, or left out of it.
	saved int
	// leftOut is the usage of the answers left out, which the next one saved adds to its own.
	leftOut Usage
}

// open returns the record of a run and the messages before it.
func (p Pending[T]) open(ctx context.Context) (*record, []Message, error) {
	if !p.conv.on {
		if p.conv.title != "" || p.conv.meta != nil {
			return nil, nil, errors.New("ai: ConversationTitle and Meta need Conversation")
		}
		return nil, nil, nil
	}
	r := &record{conversation: p.conv, agent: p.o.agent}
	var err error
	if r.owner, err = ownerOf(p.conv.owner); err != nil {
		return nil, nil, err
	}
	if p.conv.meta != nil {
		data, err := channel.MarshalJSON(p.conv.meta, anyUTF8)
		if err != nil {
			return nil, nil, fmt.Errorf("ai: encode the Meta: %w", err)
		}
		r.meta = new(string(data))
	}
	if r.id == "" {
		r.id, r.isNew = uuid.NewV7().String(), true
		r.title = cmp.Or(plain(r.title), defaultTitle(p.prompt))
		return r, nil, nil
	}
	limit := p.o.maxMessages
	if limit < 1 {
		limit = DefaultMaxConversationMessages
	}
	messages, err := Conversations(p.conv.owner).Messages(ctx, r.id, limit)
	if err != nil {
		return nil, nil, err
	}
	// Providers refuse results without their call, or a conversation that starts with an answer.
	first := slices.IndexFunc(messages, func(m Message) bool { return m.Role == RoleUser })
	if first < 0 {
		first = len(messages)
	}
	messages = messages[first:]
	r.saved = len(messages)
	return r, messages, nil
}

// leaveOut keeps the messages not saved yet out of the conversation: an answer that is no
// valid Output, and what the model was told about it.
func (r *record) leaveOut(messages []Message, usage Usage) {
	if r != nil {
		r.saved = len(messages)
		r.leftOut = r.leftOut.plus(usage)
	}
}

// save writes the messages of the run that are not in the database yet, also when the caller
// has left: their tools have already run. usage is that of the last answer among them.
func (r *record) save(ctx context.Context, messages []Message, usage Usage) error {
	if r == nil || r.saved == len(messages) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	err := db.Transaction(storage(ctx), func(ctx context.Context) error {
		return r.write(ctx, messages[r.saved:], usage.plus(r.leftOut))
	})
	if err != nil {
		return noTables(err)
	}
	r.isNew, r.saved, r.leftOut = false, len(messages), Usage{}
	return nil
}

func (r *record) write(ctx context.Context, messages []Message, usage Usage) error {
	now := core.Now(ctx).UTC()
	if r.isNew {
		err := db.Table(conversationsTable).Insert(ctx, db.Values{
			"id": r.id, "user_id": r.owner, "agent": r.agent, "title": r.title, "created_at": now, "updated_at": now,
		})
		if err != nil {
			return err
		}
	} else {
		// This also locks the row, so that the messages of two runs at once don't mix within a
		// write: a call stays next to its results.
		n, err := db.Table(conversationsTable).Where(db.Eq("id", r.id), db.Eq("user_id", r.owner)).
			Update(ctx, db.Values{"updated_at": now})
		if err != nil {
			return err
		}
		if n == 0 { // deleted while the model was writing
			return ErrConversationNotFound
		}
	}
	answer := -1
	for i, m := range messages {
		if m.Role == RoleAssistant {
			answer = i
		}
	}
	for i, m := range messages {
		data, err := channel.MarshalJSON(m, anyUTF8)
		if err != nil {
			return fmt.Errorf("ai: encode a message: %w", err)
		}
		row := db.Values{
			"conversation_id": r.id, "agent": r.agent, "role": string(m.Role), "content": plain(m.Text),
			"message": string(data), "meta": r.meta, "created_at": now,
		}
		if i == answer {
			row["input_tokens"], row["output_tokens"] = usage.InputTokens, usage.OutputTokens
		}
		if err := db.Table(messagesTable).Insert(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

// saveAfter is save for a run that ends with err, which its caller gets in place of that of
// the database.
func (r *record) saveAfter(ctx context.Context, messages []Message, usage Usage, err error) error {
	failed := r.save(ctx, messages, usage)
	if err == nil {
		return failed
	}
	if failed != nil {
		slog.ErrorContext(ctx, "ai: the conversation was not saved", "error", failed, "agent", r.agent, "conversation", r.id)
	}
	return err
}

// plain returns s without what PostgreSQL refuses in a text.
func plain(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

func defaultTitle(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(plain(prompt)), "\n")
	if runes := []rune(line); len(runes) > maxTitle {
		line = string(runes[:maxTitle])
	}
	return cmp.Or(strings.TrimSpace(line), "New conversation")
}
