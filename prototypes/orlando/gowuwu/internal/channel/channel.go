// Package channel has what only gowuwu's own channels can use. Other modules can't import it,
// so they can't call the functions of the core that need a Key.
package channel

// Key is one of the channels below. Its ID is the number of the public gowuwu.Channel.
type Key struct{ id int }

func (k Key) ID() int { return k.id }

var (
	HTTP = Key{1}
	CLI  = Key{2}
	MCP  = Key{3}
	Cron = Key{4}
)

// Names are the names of the channels, by ID. They are also the names of their tags.
var Names = []string{"", "http", "cli", "mcp", "cron"}

// Request is what a channel gives to a command. Every function is optional.
type Request struct {
	Read    func(field string) (v Raw, ok bool, err error) // ok is false when the caller didn't send it
	Outside func(kind, name string) string                 // a header, cookie or flag for a rule. Only trusted data
	Prepare func(in any) error                             // after Read and before InTransform: for the channel's own input method
	Confirm func() error                                   // after validation, right before the command
	Details func(out any) error                            // the whole output. Without it, a channel gets only the result
}

// Raw is one value sent by the caller: plain text, repeated for a list, or JSON.
type Raw struct {
	Text []string
	JSON []byte
}
