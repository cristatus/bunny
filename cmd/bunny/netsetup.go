package main

import (
	"github.com/cristatus/bunny/internal/runtime"
)

// NetsetupCmd is the inside-the-namespace half of a pasta launch: it re-enters
// Bunny under pasta while capabilities remain, installs the nftables ruleset
// when there is one, opens pinned mount sources, and execs the sandbox
// command line. Internal.
type NetsetupCmd struct {
	Rules string   `help:"nftables ruleset file to install"`
	Pin   string   `help:"Marker of mount sources to open before exec"`
	Nft   string   `help:"Absolute path to nft, resolved by the trusted parent"`
	Argv  []string `arg:"" passthrough:"" help:"Command to exec once the namespace is prepared"`
}

func (c *NetsetupCmd) Run(a *App) error {
	return runtime.ApplyNetsetup(c.Rules, c.Nft, c.Pin, c.Argv)
}
