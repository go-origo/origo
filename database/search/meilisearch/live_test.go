package meilisearch

import (
	"os"
	"testing"

	"github.com/go-origo/origo/database/search"
	"github.com/go-origo/origo/database/search/searchtest"
)

func TestLiveContract(t *testing.T) {
	url := os.Getenv("ORIGO_TEST_MEILISEARCH_URL")
	if url == "" {
		t.Skip("set ORIGO_TEST_MEILISEARCH_URL, such as http://:key@127.0.0.1:7700")
	}
	searchtest.Run(t, func(t testing.TB) search.Engine {
		e, err := Driver.Open(url)
		if err != nil {
			t.Fatal(err)
		}
		return e
	})
}
