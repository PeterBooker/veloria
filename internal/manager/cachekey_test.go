package manager

import "testing"

func TestSearchCacheKey_DistinctQueriesDoNotCollide(t *testing.T) {
	a := searchCacheKey("plugins", "x", &SearchParams{FileMatch: "y:false:", CaseInsensitive: true})
	b := searchCacheKey("plugins", "x:true:y", &SearchParams{})
	if a == b {
		t.Errorf("different queries share the cache key %q", a)
	}
}
