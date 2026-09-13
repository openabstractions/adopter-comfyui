package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

func packageFile(media, temporary string, pin packagePin) (*os.File, error) {
	path := filepath.Join(media, pin.Name)
	// Signed media can travel together. The bundled pin and the same locked
	// file checks apply whether Windows receives the file by media or HTTPS.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		path, err = download(context.Background(), installerClient, temporary, pin)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return holdVerified(path, pin)
}

func install(title string) error {
	release, core, err := readRelease(corePinBytes, adopterSealBytes)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	media := filepath.Dir(executable)
	installed, err := installedCore()
	if err != nil {
		return err
	}
	update, err := needsCore(installed, core.Version)
	if err != nil {
		return err
	}
	prompt := "Install the OpenAbstractions integration for " + release.Adopter + "?"
	if update {
		prompt += "\n\nOpenAbstractions " + core.Version + " is required and will be installed first. Windows will ask for permission to run Setup."
	}
	if message(title, prompt, 0x00000124) != 6 { // MB_YESNO | MB_ICONQUESTION | MB_DEFBUTTON2, IDYES
		return nil
	}
	temporary, err := os.MkdirTemp("", "oa-adopter-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)
	app, err := packageFile(media, temporary, release.MSI)
	if err != nil {
		return err
	}
	defer app.Close()
	if update {
		program, err := packageFile(media, temporary, setupPackage(core))
		if err != nil {
			return err
		}
		defer program.Close()
		if err := runInstaller(program, false); err != nil {
			return err
		}
		actual, err := installedCore()
		if err != nil {
			return err
		}
		if stillOld, err := needsCore(actual, core.Version); err != nil || stillOld {
			return errors.New("Setup finished without the required installed OpenAbstractions version")
		}
	}
	if err := runInstaller(app, true); err != nil {
		return err
	}
	message(title, "The OpenAbstractions integration is installed.", 0x40)
	return nil
}

func main() {
	title := "OpenAbstractions Integration Setup"
	if err := install(title); err != nil {
		message(title, err.Error(), 0x10)
		os.Exit(1)
	}
}
