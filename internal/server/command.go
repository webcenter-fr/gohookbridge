package server

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/mgutz/ansi"
	"github.com/urfave/cli/v2"
	"github.com/webcenter-fr/gohookbridge/internal/app"
)

func Command() *cli.Command {
	return &cli.Command{
		Name:  "server",
		Usage: "Make gohookbridge a relay server from your external webhook",
		Action: func(c *cli.Context) error {
			if !isatty.IsTerminal(os.Stdout.Fd()) {
				ansi.DisableColors(true)
			}
			s, err := NewServer(c)
			if err != nil {
				return err
			}
			return s.Run(context.Background())
		},
		Flags: app.ServerFlags,
		Subcommands: []*cli.Command{
			{
				Name:  "raft-prestop",
				Usage: "Wait (bounded) for higher-ordinal Raft server Pod objects to disappear before SIGTERM",
				Description: `Ordinal serialization helper for the evidence-gated H4 preStop path. It never performs
Raft operations: it only observes Pod objects. On API failure or timeout it writes
/tmp/gohookbridge-raft-prestop-expired and exits non-zero so the shell can signal
SIGTERM and continue with partial serialization.`,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "namespace", Usage: "Pod namespace", Required: true, EnvVars: []string{"POD_NAMESPACE"}},
					&cli.StringFlag{Name: "pod-name", Usage: "Current Pod name", Required: true, EnvVars: []string{"POD_NAME"}},
					&cli.StringFlag{Name: "release", Usage: "Helm release name used to select same-release Pods", Required: true},
					&cli.DurationFlag{Name: "timeout", Usage: "Maximum wait for higher-ordinal Pods", Value: preStopH4Wait},
				},
				Action: func(c *cli.Context) error {
					client, err := newK8sClientset()
					if err != nil {
						return err
					}
					return runRaftPreStop(c.Context, client, c.String("namespace"), c.String("pod-name"), c.String("release"), c.Duration("timeout"))
				},
			},
			{
				Name:  "raft-bootstrap-import",
				Usage: "Create the managed Raft bootstrap Secret with a generated CA and a cert-only legacy anchor",
				Description: `One-time offline import for an existing manual SharedCA whose private key is not
available. It verifies the public legacy certificate fingerprint, requires a real
KEK file, and creates a two-key STAGED SharedCA keyring (legacy trust-only anchor
plus a new provider-generated CA). It refuses every existing Secret and prints
only metadata and public fingerprints. Never pass the KEK or any token on argv.`,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "namespace", Usage: "Secret namespace", Required: true, EnvVars: []string{"POD_NAMESPACE"}},
					&cli.StringFlag{Name: "secret", Usage: "Managed bootstrap Secret name", Required: true},
					&cli.StringFlag{Name: "legacy-ca-cert", Usage: "Public legacy CA certificate (PEM)", Required: true},
					&cli.StringFlag{Name: "legacy-ca-sha256", Usage: "Expected legacy CA certificate SHA-256 (hex, colons optional)", Required: true},
					&cli.StringFlag{Name: "cluster-id", Usage: "Adopted cluster identity", Required: true},
					&cli.Uint64Flag{Name: "generation", Usage: "Cluster generation", Required: true},
					&cli.StringFlag{Name: "at-rest-key-file", Usage: "Shared KEK file used to seal the new private key", Required: true},
					&cli.StringFlag{Name: "ca-common-name", Usage: "Generated managed CA common name", Value: "raft-ca"},
					&cli.StringFlag{Name: "ca-organization", Usage: "Generated managed CA organization", Value: "gohookbridge-raft"},
					&cli.DurationFlag{Name: "ca-validity", Usage: "Generated managed CA validity", Value: 30 * 365 * 24 * time.Hour},
				},
				Action: func(c *cli.Context) error {
					client, err := newK8sClientset()
					if err != nil {
						return err
					}
					summary, err := runRaftBootstrapImport(c.Context, client, raftBootstrapImportOptions{
						Namespace:      c.String("namespace"),
						Secret:         c.String("secret"),
						LegacyCAPath:   c.String("legacy-ca-cert"),
						LegacyCASHA256: c.String("legacy-ca-sha256"),
						ClusterID:      c.String("cluster-id"),
						Generation:     c.Uint64("generation"),
						AtRestKeyFile:  c.String("at-rest-key-file"),
						CACommonName:   c.String("ca-common-name"),
						Organization:   c.String("ca-organization"),
						CAValidity:     c.Duration("ca-validity"),
					})
					if err != nil {
						return err
					}
					fmt.Fprint(os.Stdout, formatRaftBootstrapImportSummary(summary))
					return nil
				},
			},
			{
				Name:        "migrate-config",
				Usage:       "Migrate deprecated environment variables to a bootstrap.yaml config",
				Description: `Reads deprecated environment variables (GOSMEE_WEBHOOK_SIGNATURE, GOSMEE_ALLOWED_IPS, etc.) and outputs a bootstrap.yaml configuration to stdout.`,
				Action: func(_ *cli.Context) error {
					return migrateConfig(nil)
				},
			},
		},
	}
}
