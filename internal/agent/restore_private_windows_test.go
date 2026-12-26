package agent

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Temp may inherit grants to other users. Make these test directories
// private explicitly; production must not modify the operator's ACLs.
func setRestoreTestAccess(t *testing.T, path string, private bool) {
	t.Helper()
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	rules := "D:P(A;OICI;FA;;;" + me.User.Sid.String() + ")"
	if !private {
		rules += "(A;OICI;FR;;;WD)"
	}
	sd, err := windows.SecurityDescriptorFromString(rules)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}
