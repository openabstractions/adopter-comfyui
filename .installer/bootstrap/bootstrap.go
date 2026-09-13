package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"openabstractions/adopter-bootstrap/distribution"
)

// Packaging writes the approved records into the executable before signing it.
var corePinBytes, adopterSealBytes []byte

const releaseBase = "https://github.com/openabstractions/"
const maximumPackageBytes = 2 * 1024 * 1024 * 1024

var (
	versionShape = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	digestShape  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	certShape    = regexp.MustCompile(`^[0-9A-F]{64}$`)
)

type packagePin struct {
	Name        string
	URL         string
	SHA256      string
	Bytes       int64
	Certificate string
}

type seal struct {
	Adopter       string
	Version       string
	CorePinSHA256 string
	MSI           packagePin
}

func readRelease(coreBytes, sealBytes []byte) (seal, *distribution.CorePin, error) {
	var record seal
	decoder := json.NewDecoder(bytes.NewReader(sealBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return seal{}, nil, fmt.Errorf("read adopter release: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return seal{}, nil, errors.New("unexpected data after the adopter release")
	}
	switch record.Adopter {
	case "comfyui", "opencode":
	default:
		return seal{}, nil, errors.New("unknown adopter")
	}
	if !versionShape.MatchString(record.Version) || !digestShape.MatchString(record.CorePinSHA256) ||
		fmt.Sprintf("%x", sha256.Sum256(coreBytes)) != record.CorePinSHA256 {
		return seal{}, nil, errors.New("the embedded release version or CorePin digest differs")
	}
	pin, err := distribution.DecodeCorePin(coreBytes)
	if err != nil {
		return seal{}, nil, fmt.Errorf("decode pinned core release: %w", err)
	}
	if pin.Schema != 1 || !versionShape.MatchString(pin.Version) || pin.Release != releaseBase+"redist/releases/tag/v"+pin.Version {
		return seal{}, nil, errors.New("CorePin names an unexpected core release")
	}
	setup, msi := setupPackage(pin), record.MSI
	for _, pkg := range []packagePin{setup, msi} {
		if pkg.Bytes <= 0 || pkg.Bytes >= maximumPackageBytes || !digestShape.MatchString(pkg.SHA256) ||
			!certShape.MatchString(pkg.Certificate) {
			return seal{}, nil, errors.New("the installer records contain an invalid package size, digest, or signer")
		}
	}
	if setup.Name != "OpenAbstractions-Setup-"+pin.Version+".exe" ||
		setup.URL != releaseBase+"redist/releases/download/v"+pin.Version+"/"+setup.Name ||
		msi.Name != record.Adopter+"-"+record.Version+".msi" ||
		msi.URL != releaseBase+"adopter-"+record.Adopter+"/releases/download/v"+record.Version+"/"+msi.Name {
		return seal{}, nil, errors.New("the installer records name an unexpected Setup, MSI, or download URL")
	}
	return record, pin, nil
}

func setupPackage(pin *distribution.CorePin) packagePin {
	setup := pin.Setup
	return packagePin{setup.Name, setup.URL, setup.SHA256, setup.Bytes, setup.Signer.SHA256}
}

func needsCore(installed, required string) (bool, error) {
	if installed == "" {
		return true, nil
	}
	if !versionShape.MatchString(installed) || !versionShape.MatchString(required) {
		return false, errors.New("the installed or required OpenAbstractions version is invalid")
	}
	have, want := strings.Split(installed, "."), strings.Split(required, ".")
	for i := range have {
		a, errA := strconv.ParseUint(have[i], 10, 32)
		b, errB := strconv.ParseUint(want[i], 10, 32)
		if errA != nil || errB != nil {
			return false, errors.New("the installed or required OpenAbstractions version is out of range")
		}
		if a != b {
			return a < b, nil
		}
	}
	return false, nil
}

func githubRedirect(request *http.Request, previous []*http.Request) error {
	host := request.URL.Hostname()
	if len(previous) >= 10 || request.URL.Scheme != "https" ||
		(host != "github.com" && !strings.HasSuffix(host, ".githubusercontent.com")) {
		return errors.New("GitHub installer download redirect left the approved service")
	}
	return nil
}

func download(ctx context.Context, client *http.Client, directory string, pin packagePin) (string, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", pin.URL, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		// A redirected asset URL can embed a temporary credential.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return "", fmt.Errorf("download %s: %w", pin.Name, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK ||
		(response.ContentLength >= 0 && response.ContentLength != pin.Bytes) {
		return "", fmt.Errorf("the download for %s has unexpected status or size", pin.Name)
	}
	path := filepath.Join(directory, pin.Name)
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	verifyErr := verifyBytes(io.TeeReader(response.Body, out), pin)
	if err := errors.Join(verifyErr, out.Close()); err != nil {
		return "", err
	}
	return path, nil
}

func verifyBytes(reader io.Reader, expected packagePin) error {
	digest := sha256.New()
	count, err := io.Copy(digest, io.LimitReader(reader, expected.Bytes+1))
	if err != nil {
		return err
	}
	if count != expected.Bytes || hex.EncodeToString(digest.Sum(nil)) != expected.SHA256 {
		return fmt.Errorf("%s differs from its pinned size or SHA-256", expected.Name)
	}
	return nil
}

var installerClient = &http.Client{
	CheckRedirect: githubRedirect,
	Timeout:       25 * time.Minute,
}
