package other

import "github.com/gowuwu/gowuwu"

// Another author picked the same type name and the same value name.
type Langs[S any] struct{ gowuwu.Ext[S] }

var Current = gowuwu.NewValue(func(*gowuwu.Call) (string, error) { return "other", nil })

func (l Langs[S]) Lang() string { s, _ := Current.Get(l.Ctx()); return s }
