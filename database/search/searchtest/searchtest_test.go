package searchtest_test

import (
	"testing"

	"github.com/go-origo/origo/database/search"
	"github.com/go-origo/origo/database/search/searchtest"
)

func TestFakeContract(t *testing.T) {
	searchtest.Run(t, func(testing.TB) search.Engine { return searchtest.New() })
}
