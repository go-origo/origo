package core

import "github.com/go-origo/origo/internal/channel"

// New is the test-only typed form of newApp, for the tests of this package and of
// core_test. Applications use origo.New or origo.Run.
func New[S any](app S, channels ...Channel) *S {
	chs := make([]any, len(channels))
	for i, ch := range channels {
		chs[i] = ch
	}
	self := &app
	if !channel.NewApp(self, chs, nil, nil, nil) {
		return nil
	}
	return self
}
