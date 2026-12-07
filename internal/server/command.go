package server

import (
	"context"
	"os"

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
