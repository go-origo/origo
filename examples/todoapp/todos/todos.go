// Package todos implements todo domain commands without importing any transport channel.
package todos

import (
	"context"
	"encoding/csv"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/money"
)

// Todo represents a todo item.
type Todo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	By    string `json:"by"`
}

type (
	// TodoNotFound indicates the requested todo does not exist.
	TodoNotFound struct{ core.NotFound[TodoNotFound] }
	// NoCredit demonstrates an overridden 402 HTTP status on a Forbidden error.
	NoCredit struct {
		core.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
	}
	// NameTaken demonstrates a custom code, Error() message, and payload field.
	NameTaken struct {
		core.Conflict[NameTaken] `code:"title_taken"`
		Name                     string `json:"name"`
	}
)

// Error returns a formatted message containing the taken title.
func (e NameTaken) Error() string { return fmt.Sprintf("%q is taken", e.Name) }

// Service holds application-scoped todo state.
type Service struct {
	Audit      *core.Lazy[string]
	StorePath  string
	mu         sync.Mutex
	nextID     int
	todos      []Todo
	sweeps     atomic.Int64
	auditReady atomic.Bool
}

type persistedState struct {
	NextID int    `json:"nextId"`
	Todos  []Todo `json:"todos"`
	Sweeps int64  `json:"sweeps"`
}

func (s *Service) loadLocked() error {
	if s.StorePath == "" {
		return nil
	}
	data, err := os.ReadFile(s.StorePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	maxID := st.NextID
	for _, t := range st.Todos {
		if t.ID > maxID {
			maxID = t.ID
		}
	}
	s.nextID = maxID
	s.todos = st.Todos
	s.sweeps.Store(st.Sweeps)
	return nil
}

func (s *Service) saveLocked() error {
	if s.StorePath == "" {
		return nil
	}
	dir := filepath.Dir(s.StorePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(persistedState{
		NextID: s.nextID,
		Todos:  s.todos,
		Sweeps: s.sweeps.Load(),
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".todoapp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, s.StorePath)
}

// NewTodo is the input for creating a todo.
type NewTodo struct {
	Title string    `json:"title" validate:"required,max=100"`
	User  auth.User `ext:"auth"`
}

// InTransform trims leading and trailing whitespace from Title.
func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

// Created is the response returned after creating a todo.
type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

// Create inserts a new todo for the authenticated user.
func (s *Service) Create(ctx context.Context, in NewTodo) (Created, core.Err2[NoCredit, NameTaken]) {
	if s.Audit != nil {
		if _, err := s.Audit.Get(ctx); err != nil {
			return Created{}, err
		}
		s.auditReady.Store(true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return Created{}, err
	}
	if in.Title == "paid" {
		return Created{}, NoCredit{}
	}
	for _, t := range s.todos {
		if t.Title == in.Title {
			return Created{}, NameTaken{Name: in.Title}
		}
	}
	s.nextID++
	todo := Todo{ID: s.nextID, Title: in.Title, By: in.User.Name}
	s.todos = append(s.todos, todo)
	if err := s.saveLocked(); err != nil {
		return Created{}, err
	}
	return Created{Location: fmt.Sprintf("/v1/todos/%d", todo.ID), Todo: todo}, nil
}

// TodoID identifies a todo by numeric ID.
type TodoID struct {
	ID int `json:"id" validate:"required,min=1"`
}

// Get fetches a single todo by ID.
func (s *Service) Get(_ context.Context, in TodoID) (Todo, core.Err[TodoNotFound]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return Todo{}, err
	}
	for _, t := range s.todos {
		if t.ID == in.ID {
			return t, nil
		}
	}
	return Todo{}, fmt.Errorf("todo %d: %w", in.ID, TodoNotFound{})
}

// DeleteTodo identifies a todo to remove with dynamic CLI confirmation.
type DeleteTodo struct {
	ID   int       `json:"id" validate:"required,min=1"`
	User auth.User `ext:"auth"`
}

// CLIConfirm asks for interactive confirmation before deleting the target todo.
func (in DeleteTodo) CLIConfirm(context.Context) string {
	if in.ID <= 0 {
		return ""
	}
	return fmt.Sprintf("Delete todo #%d?", in.ID)
}

// Delete removes a single todo by ID and returns the deleted item.
func (s *Service) Delete(_ context.Context, in DeleteTodo) (Todo, core.Err[TodoNotFound]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return Todo{}, err
	}
	for i, t := range s.todos {
		if t.ID == in.ID {
			s.todos = append(s.todos[:i], s.todos[i+1:]...)
			if err := s.saveLocked(); err != nil {
				return Todo{}, err
			}
			return t, nil
		}
	}
	return Todo{}, fmt.Errorf("todo %d: %w", in.ID, TodoNotFound{})
}

// Search queries todos with optional authentication and an outside trace header/flag.
type Search struct {
	Query string            `json:"query" http:"query=q"`
	Trace string            `json:"trace" http:"header=X-Trace" cli:"flag=trace-id"`
	User  auth.OptionalUser `ext:"auth"`
}

// Page holds filtered todos along with caller metadata.
type Page struct {
	For   string `json:"for"`
	Trace string `json:"trace"`
	Todos []Todo `json:"todos"`
}

// List returns matching todos for anonymous or authenticated callers.
func (s *Service) List(_ context.Context, in Search) (Page, core.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return Page{}, err
	}
	page := Page{For: "everybody", Trace: in.Trace, Todos: []Todo{}}
	if u, ok := in.User.User(); ok {
		page.For = u.Name
	}
	for _, t := range s.todos {
		if strings.Contains(t.Title, in.Query) {
			page.Todos = append(page.Todos, t)
		}
	}
	return page, nil
}

// Stream sends each todo as one item, on HTTP as a Server-Sent Event.
func (s *Service) Stream(_ context.Context, _ core.NoInput, out *core.Stream[Todo]) core.NoErrors {
	s.mu.Lock()
	err := s.loadLocked()
	list := slices.Clone(s.todos)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, t := range list {
		if err := out.Send(t); err != nil {
			return err
		}
	}
	return nil
}

// DeleteAll clears all todos.
func (s *Service) DeleteAll(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return core.NoOutput{}, err
	}
	s.todos = nil
	s.nextID = 0
	return core.NoOutput{}, s.saveLocked()
}

// Payment is the input for Pay.
type Payment struct {
	Amount money.Money `json:"amount" validate:"positive"`
	User   auth.User   `ext:"auth"`
}

// Receipt is returned by Pay.
type Receipt struct {
	By     string      `json:"by"`
	Amount money.Money `json:"amount"`
}

// Pay processes a payment using the custom Money type and positive rule.
func Pay(_ context.Context, in Payment) (Receipt, core.NoErrors) {
	return Receipt{By: in.User.Name, Amount: in.Amount}, nil
}

// CSVExport returns todos formatted as CSV on HTTP and raw text on CLI.
type CSVExport struct {
	ContentType string `http:"header=Content-Type" default:"text/csv"`
	Body        string `result:"*"`
}

// CLIFormat writes CSV, stripping terminal controls from cells for interactive output.
func (e CSVExport) CLIFormat(w io.Writer) error {
	if !isTTY(w) {
		_, err := io.WriteString(w, e.Body)
		return err
	}
	return writeTerminalCSV(w, e.Body)
}

func writeTerminalCSV(w io.Writer, body string) error {
	rows := csv.NewReader(strings.NewReader(body))
	out := csv.NewWriter(w)
	for {
		row, err := rows.Read()
		if err == io.EOF {
			out.Flush()
			return out.Error()
		}
		if err != nil {
			return err
		}
		for i, cell := range row {
			row[i] = csvCell(sanitize(cell))
		}
		if err := out.Write(row); err != nil {
			return err
		}
	}
}

// Export renders all todos as CSV.
func (s *Service) Export(context.Context, core.NoInput) (CSVExport, core.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return CSVExport{}, err
	}
	var b strings.Builder
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"id", "title", "by"})
	for _, t := range s.todos {
		_ = w.Write([]string{strconv.Itoa(t.ID), csvCell(t.Title), csvCell(t.By)})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return CSVExport{}, err
	}
	return CSVExport{Body: b.String()}, nil
}

// csvCell quotes a cell that a spreadsheet would run as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// WindowInput demonstrates time.Duration validation and cross-field Validate.
type WindowInput struct {
	Start time.Duration `json:"start" validate:"min=1s"`
	End   time.Duration `json:"end" validate:"min=1s"`
	User  auth.User     `ext:"auth"`
}

// Validate enforces that End is strictly after Start.
func (in *WindowInput) Validate(context.Context) error {
	if in.End <= in.Start {
		return core.ValidationErrors(core.FieldError{Field: "end", Message: "must be after start"})
	}
	return nil
}

// WindowOut reports the scheduled duration span.
type WindowOut struct {
	Span time.Duration `json:"span"`
	By   string        `json:"by"`
}

// ScheduleWindow returns the duration span between Start and End.
func ScheduleWindow(_ context.Context, in WindowInput) (WindowOut, core.NoErrors) {
	return WindowOut{Span: in.End - in.Start, By: in.User.Name}, nil
}

// SessionOut demonstrates setting an HTTP cookie from a command output.
type SessionOut struct {
	Cookie *http.Cookie `http:"header=Set-Cookie"`
	User   string       `result:"*"`
}

// IssueSession issues a session cookie for the signed-in user.
func IssueSession(_ context.Context, in struct {
	User auth.User `ext:"auth"`
}) (SessionOut, core.NoErrors) {
	return SessionOut{
		Cookie: &http.Cookie{Name: "todo_sid", Value: "sid:" + in.User.Name, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}, //nolint:gosec // G124: local HTTP demo omits Secure so localhost browsers send the cookie
		User:   in.User.Name,
	}, nil
}

// ReadSession reads a session cookie sent by the HTTP client.
func ReadSession(_ context.Context, in struct {
	Session string `http:"cookie=todo_sid" validate:"required"`
}) (string, core.NoErrors) {
	return in.Session, nil
}

// Summary reports the current todo count and application build version.
type Summary struct {
	Version string `json:"version"`
	Count   int    `json:"count"`
}

// CLIFormat renders the summary as aligned text for CLI callers.
func (s Summary) CLIFormat(w io.Writer) error {
	_, err := fmt.Fprintf(w, "Version: %s\nTodos:   %d\n", s.Version, s.Count)
	return err
}

// Summarize returns the current todo count and the version of the app running ctx.
func (s *Service) Summarize(ctx context.Context, _ core.NoInput) (Summary, core.NoErrors) {
	app, err := origo.AppOf(ctx)
	if err != nil {
		return Summary{}, err
	}
	return s.Summary(app.Version)
}

// Summary returns the current todo count with version, for callers outside a
// command, such as MCP resources, whose ctx belongs to no app.
func (s *Service) Summary(version string) (Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return Summary{}, err
	}
	return Summary{Version: version, Count: len(s.todos)}, nil
}

// PurgeExpired executes scheduled todo housekeeping and increments SweepCount.
func (s *Service) PurgeExpired(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return core.NoOutput{}, err
	}
	s.sweeps.Add(1)
	return core.NoOutput{}, s.saveLocked()
}

// SweepCount returns the number of completed scheduled housekeeping runs.
func (s *Service) SweepCount() int64 { return s.sweeps.Load() }

// AuditInitialized reports whether the lazy audit dependency has been initialized.
func (s *Service) AuditInitialized() bool { return s.auditReady.Load() }

// StoreLabel returns the active persistence backend description.
func (s *Service) StoreLabel() string {
	if s.StorePath == "" {
		return "memory"
	}
	return s.StorePath
}

// OpsStatus reports build, store, cron sweep, and lazy initialization status.
type OpsStatus struct {
	Version          string `json:"version"`
	Todos            int    `json:"todos"`
	Sweeps           int64  `json:"sweeps"`
	AuditInitialized bool   `json:"auditInitialized"`
	Store            string `json:"store"`
}

// CLIFormat renders runtime status as aligned text for CLI callers.
func (o OpsStatus) CLIFormat(w io.Writer) error {
	_, err := fmt.Fprintf(
		w,
		"Version:           %s\nTodos:             %d\nSweeps:            %d\nAudit initialized: %t\nStore:             %s\n",
		o.Version, o.Todos, o.Sweeps, o.AuditInitialized, o.Store,
	)
	return err
}

// OpsStatus returns runtime diagnostics, with the version of the app running ctx,
// without eagerly initializing Lazy dependencies.
func (s *Service) OpsStatus(ctx context.Context, _ core.NoInput) (OpsStatus, core.NoErrors) {
	app, err := origo.AppOf(ctx)
	if err != nil {
		return OpsStatus{}, err
	}
	return s.Status(app.Version)
}

// Status is OpsStatus with version, for callers outside a command, such as MCP
// resources.
func (s *Service) Status(version string) (OpsStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return OpsStatus{}, err
	}
	return OpsStatus{
		Version:          version,
		Todos:            len(s.todos),
		Sweeps:           s.sweeps.Load(),
		AuditInitialized: s.AuditInitialized(),
		Store:            s.StoreLabel(),
	}, nil
}

// SweepResult reports the sweep counter after manually triggering the cron job.
type SweepResult struct {
	Sweeps int64 `json:"sweeps"`
}

// ReleaseCheck showcases the expanded 41-rule validator and cross-field comparisons.
type ReleaseCheck struct {
	Version        string    `json:"version" validate:"required,semver"`
	ConfirmVersion string    `json:"confirmVersion" validate:"omitempty,eqfield=Version"`
	Channel        string    `json:"channel" validate:"omitempty,oneof=canary beta stable"`
	Slug           string    `json:"slug" validate:"omitempty,lowercase,excludes=admin,regexp=^[a-z0-9-]+$"`
	Color          string    `json:"color" validate:"omitempty,hexcolor"`
	Host           string    `json:"host" validate:"omitempty,hostname"`
	BindIP         string    `json:"bindIp" validate:"omitempty,ipv4"`
	Network        string    `json:"network" validate:"omitempty,cidr"`
	ReleaseAt      string    `json:"releaseAt" validate:"omitempty,datetime=RFC3339"`
	ContactPhone   string    `json:"contactPhone" validate:"omitempty,e164"`
	Tags           []string  `json:"tags" validate:"omitempty,unique"`
	MinReplicas    int       `json:"minReplicas" validate:"omitempty,gte=1"`
	MaxReplicas    int       `json:"maxReplicas" validate:"omitempty,gtefield=MinReplicas"`
	User           auth.User `ext:"auth"`
}

// ReleaseReport echoes validated release metadata back to the caller.
type ReleaseReport struct {
	By             string   `json:"by"`
	Version        string   `json:"version"`
	ConfirmVersion string   `json:"confirmVersion,omitzero"`
	Channel        string   `json:"channel,omitzero"`
	Slug           string   `json:"slug,omitzero"`
	Color          string   `json:"color,omitzero"`
	Host           string   `json:"host,omitzero"`
	BindIP         string   `json:"bindIp,omitzero"`
	Network        string   `json:"network,omitzero"`
	ReleaseAt      string   `json:"releaseAt,omitzero"`
	ContactPhone   string   `json:"contactPhone,omitzero"`
	Tags           []string `json:"tags,omitzero"`
	MinReplicas    int      `json:"minReplicas,omitzero"`
	MaxReplicas    int      `json:"maxReplicas,omitzero"`
}

// CheckRelease validates release readiness inputs across all channels.
func CheckRelease(_ context.Context, in ReleaseCheck) (ReleaseReport, core.NoErrors) {
	return ReleaseReport{
		By:             in.User.Name,
		Version:        in.Version,
		ConfirmVersion: in.ConfirmVersion,
		Channel:        in.Channel,
		Slug:           in.Slug,
		Color:          in.Color,
		Host:           in.Host,
		BindIP:         in.BindIP,
		Network:        in.Network,
		ReleaseAt:      in.ReleaseAt,
		ContactPhone:   in.ContactPhone,
		Tags:           in.Tags,
		MinReplicas:    in.MinReplicas,
		MaxReplicas:    in.MaxReplicas,
	}, nil
}
