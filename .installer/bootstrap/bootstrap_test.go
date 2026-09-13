package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"openabstractions/adopter-bootstrap/distribution"
)

func TestNeedsCore(t *testing.T) {
	for _, test := range []struct {
		installed string
		needs     bool
	}{
		{"", true}, {"0.8.1", true}, {"0.9.0", false}, {"0.10.0", false}, {"1.0.0", false},
	} {
		got, err := needsCore(test.installed, "0.9.0")
		if got != test.needs || err != nil {
			t.Fatalf("installed %q: needs = %v, err = %v", test.installed, got, err)
		}
	}
	if _, err := needsCore("0.9.0-preview", "0.9.0"); err == nil {
		t.Fatal("accepted an unrecognized installed version")
	}
}

func TestReleaseBindsCorePinAndBothPublicURLs(t *testing.T) {
	core := distribution.CorePin{
		Schema: 1, Version: "0.9.0", Release: releaseBase + "redist/releases/tag/v0.9.0",
		Setup: distribution.PinnedSetup{
			Name: "OpenAbstractions-Setup-0.9.0.exe", Bytes: 100,
			URL:    releaseBase + "redist/releases/download/v0.9.0/OpenAbstractions-Setup-0.9.0.exe",
			SHA256: strings.Repeat("1", 64), Signer: distribution.SetupSigner{SHA256: strings.Repeat("A", 64)},
		},
	}
	coreBytes := distribution.EncodeCorePin(&core)
	for _, adopter := range []string{"comfyui", "opencode"} {
		msiName := adopter + "-0.9.0.msi"
		record := seal{
			Adopter: adopter, Version: "0.9.0", CorePinSHA256: fmt.Sprintf("%x", sha256.Sum256(coreBytes)),
			MSI: packagePin{msiName, releaseBase + "adopter-" + adopter + "/releases/download/v0.9.0/" + msiName,
				strings.Repeat("2", 64), 50, strings.Repeat("B", 64)},
		}
		sealBytes, _ := json.Marshal(record)
		if _, pin, err := readRelease(coreBytes, sealBytes); err != nil || pin.Version != core.Version {
			t.Fatalf("valid %s inputs failed: %v", adopter, err)
		}
		if _, _, err := readRelease(append(coreBytes, ' '), sealBytes); err == nil || !strings.Contains(err.Error(), "CorePin digest") {
			t.Fatalf("altered CorePin returned %v", err)
		}
		record.MSI.URL = releaseBase + "redist/releases/download/v0.9.0/" + msiName
		sealBytes, _ = json.Marshal(record)
		if _, _, err := readRelease(coreBytes, sealBytes); err == nil {
			t.Fatal("accepted an MSI from a different release repository")
		}
	}
}

func TestDownloadRejectsChangedPackage(t *testing.T) {
	pinned := "original"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := pinned
		if r.URL.Path == "/changed" {
			content = "modified"
		}
		fmt.Fprint(w, content)
	}))
	defer server.Close()
	pin := packagePin{Name: "comfyui-0.9.0.msi", URL: server.URL, Bytes: int64(len(pinned)),
		SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(pinned)))}
	path, err := download(context.Background(), server.Client(), t.TempDir(), pin)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != pinned {
		t.Fatalf("got %q, err %v", got, err)
	}
	pin.URL += "/changed"
	if _, err := download(context.Background(), server.Client(), t.TempDir(), pin); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("changed package returned %v", err)
	}
}
