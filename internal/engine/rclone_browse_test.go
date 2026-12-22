package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
)

func TestRcloneFolderListing(t *testing.T) {
	var items []string
	collect := func(name string) { items = append(items, name) }
	_, _, err := NewResticEngine().BrowseRcloneRoot(t.Context(), "other:root", collect)
	if !errors.Is(err, agent.ErrPathNotAllowed) {
		t.Fatalf("missing authorization: %v", err)
	}
	listing := `[{"Path":"one\ntwo","IsDir":true},{"Path":"file","IsDir":false},
		{"Path":"a/b","IsDir":true},{"Path":"站点 1","IsDir":true}]`
	if err := readRemoteFolders(strings.NewReader(listing), collect); err != nil || !slices.Equal(items, []string{"站点 1"}) {
		t.Fatalf("unexpected listing: %v %v", items, err)
	}
	for _, bad := range []string{"", "{}", "[", `[{},`, `[{"Path":1}]`, `[] []`} {
		if err := readRemoteFolders(strings.NewReader(bad), collect); err == nil {
			t.Errorf("accepted malformed listing: %s", bad)
		}
	}
}
