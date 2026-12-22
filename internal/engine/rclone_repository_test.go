package engine

import (
	"errors"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
)

func TestRcloneRepositoryScope(t *testing.T) {
	for _, roots := range [][]string{{"drive:"}, {"drive:/absolute"}, {"drive:../shared"}, {":local:tmp"}, {"drive,key=val:tmp"}, {"drive:a", "drive:a/child"}, {"drive:a", "drive:A"}} {
		if ValidateRcloneRoots(roots) == nil {
			t.Errorf("accepted invalid roots %q", roots)
		}
	}
	r := NewResticEngine()
	r.RcloneRoots = []string{"drive:备份", "r2:bucket/panel"}
	if err := ValidateRcloneRoots(r.RcloneRoots); err != nil {
		t.Fatal(err)
	}
	for _, good := range []string{"rclone:drive:备份/项目 1", "rclone:r2:bucket/panel/site-02"} {
		if err := r.CheckRemote(good); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"drive:备份", "drive:备份/", "drive:备份2/site", "other:备份/site", "drive:备份/..", "drive:备份/site/next", "drive:备份/a:b", "drive:备份/a\\b", "drive:备份/a\n", "drive:备份/a.", "drive:备份/site,config=x"} {
		if !errors.Is(r.CheckRemote("rclone:"+bad), agent.ErrPathNotAllowed) {
			t.Errorf("accepted %q", bad)
		}
	}
}
