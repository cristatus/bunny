package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/charmbracelet/log"

	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/shim"
)

// PinCmd writes a project-local version pin to ./.bunny-version so the given
// capability resolves to a specific version in this directory tree.
type PinCmd struct {
	Capability string `arg:"" optional:"" help:"Capability to pin (e.g. node, jdk)"`
	Version    string `arg:"" optional:"" help:"Version (22) or package ID (corretto-21)"`
	Init       bool   `help:"Create pins from effective installed SDK selections"`
}

func (c *PinCmd) Run(a *App) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}
	if c.Init {
		if c.Capability != "" || c.Version != "" {
			return fmt.Errorf("--init cannot be combined with a capability or version")
		}
		return a.withMutation(a.context(), func() error { return c.initialize(a, cwd) })
	}
	if c.Capability == "" || c.Version == "" {
		return fmt.Errorf("provide a capability and version, or --init")
	}
	pin := shim.ProjectPin{Capability: c.Capability, Value: c.Version, Source: filepath.Join(cwd, shim.ProjectVersionFile)}
	if err := pin.Validate(); err != nil {
		return err
	}
	return a.withMutation(a.context(), func() error {
		if a.State.IsInstalled(pin.PackageID()) {
			if err := pin.CheckInstalled(a.State); err != nil {
				return err
			}
		}
		if err := shim.WriteProjectVersion(cwd, c.Capability, pin.Value); err != nil {
			return fmt.Errorf("write pin: %w", err)
		}
		log.Info("Pinned", "capability", c.Capability, "version", pin.Value,
			"file", filepath.Join(cwd, shim.ProjectVersionFile))
		p := a.status()
		p.Println()
		p.Print(pinConfirmation(c.Capability, pin.Value))
		if candidate := pin.PackageID(); !a.State.IsInstalled(candidate) {
			log.Warn("pinned version is not installed", "package", candidate)
		}
		return nil
	})
}

// pinConfirmation is the one-line result of a successful pin.
func pinConfirmation(capability, version string) string {
	return fmt.Sprintf("pinned %s to %s in ./%s\n", capability, version, shim.ProjectVersionFile)
}

// UnpinCmd removes a capability's pin from ./.bunny-version.
type UnpinCmd struct {
	Capability string `arg:"" help:"Capability to unpin (e.g. node, jdk)"`
}

func (c *UnpinCmd) Run(a *App) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}
	if err := manifest.ValidateID(c.Capability); err != nil {
		return fmt.Errorf("invalid capability %q: %w", c.Capability, err)
	}
	return a.withMutation(a.context(), func() error {
		removed, err := shim.RemoveProjectVersion(cwd, c.Capability)
		if err != nil {
			return fmt.Errorf("remove pin: %w", err)
		}
		log.Info("Unpinned", "capability", c.Capability, "removed", removed,
			"file", filepath.Join(cwd, shim.ProjectVersionFile))
		p := a.status()
		p.Println()
		if !removed {
			p.Println("no pin to remove for " + c.Capability)
			return nil
		}
		p.Println("unpinned " + c.Capability)
		return nil
	})
}
