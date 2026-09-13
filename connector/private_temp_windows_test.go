package main

import (
	"testing"

	"golang.org/x/sys/windows"
)

// privateTempDir is t.TempDir with a protected DACL for the current user and
// SYSTEM. %TEMP% may grant other accounts modify rights that the Finish lock
// check refuses as shared; the product check stays strict.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sddl := "D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")(A;OICI;FA;;;SY)"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	return dir
}
