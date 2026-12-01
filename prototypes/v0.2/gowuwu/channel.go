package gowuwu

import (
	"fmt"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Channel is a way to run a command. Only gowuwu has channels: to read a queue or to write a
// bot, use Start and Call. It is zero for a call that starts in Go code.
type Channel int

// Each number is the ID of the channel's Key.
const (
	HTTP Channel = iota + 1
	CLI
	MCP
	Cron
)

func (c Channel) String() string {
	if c < 0 || int(c) >= len(channel.Names) {
		return fmt.Sprintf("Channel(%d)", int(c))
	}
	return channel.Names[c]
}

// MarshalText writes the name, for example in a JSON log.
func (c Channel) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// Exposed reports whether the command is on a channel. Every Each gets the same answer,
// whatever the order of the extensions, because only the chain connects a command. Its
// address isn't known yet: another Each can still change its name.
func (c *Command) Exposed(ch Channel) bool { return c.node.on[ch] }

// ---- only for channels ------------------------------------------------------

// Connect puts this command on a channel as soon as the chain is written. details are the
// channel's own, for Command.Find.
func (e *Ext[S]) Connect(k channel.Key, details any) *S {
	self := e.SetCommand(details)
	if n := e.node; n.cmd != nil {
		n.connect(k)
	}
	return self
}

func (n *node) connect(k channel.Key) {
	if k.ID() == 0 { // it would look like a call from Go
		n.fail("%s: %s needs the key of a channel", n.core.caller(), n.core.method())
		return
	}
	if n.on == nil {
		n.on = map[Channel]bool{}
	}
	n.on[Channel(k.ID())] = true
}

// Plan runs f at Build for every command below on this channel, after every Each. The
// command is final: its name, its fields and its errors can't change anymore.
func (a *Core[S]) Plan(k channel.Key, f func(*Command) error) *S {
	n := a.open()
	n.core.plans = append(n.core.plans, plan{n, Channel(k.ID()), f})
	return a.self
}

// Help lets the CLI answer a request for help before Init. Nothing else runs if f returns true.
func (a *Core[S]) Help(_ channel.Key, f func(args []string) bool) *S {
	a.open().core.help = f
	return a.self
}

type plan struct {
	n  *node
	on Channel
	f  func(*Command) error
}

// Place says where a channel offers a command. Two commands can't have the same address.
func (c *Command) Place(k channel.Key, address string) error {
	id := channel.Names[k.ID()] + " " + address
	if other := c.node.core.places[id]; other != nil {
		return fmt.Errorf("%s %q is already used at %s", channel.Names[k.ID()], address, other.At)
	}
	c.node.core.places[id] = c
	return nil
}
