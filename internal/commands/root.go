package commands

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"tbc/internal/terabox"
	"tbc/internal/util"

	"github.com/urfave/cli/v3"
)

const (
	CliName           = "tbc"
	CookieFileOptName = "cookie-file"
)

var app = &cli.Command{
	Name:    CliName,
	Authors: []any{"SHA-5010"},
	Usage:   "TeraBox CLI client\n   Run without arguments to enter interactive mode.",
	CommandNotFound: func(ctx context.Context, c *cli.Command, s string) {
		cli.ShowAppHelpAndExit(c, 3)
	},
	EnableShellCompletion: true,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:    CookieFileOptName,
			Usage:   "TeraBox cookie file\n # if not specified, use TERABOX_COOKIE environment variable",
			Aliases: []string{"c"},
		},
	},
	Commands: []*cli.Command{
		listCmd,
		moveCmd,
		copyCmd,
		removeCmd,
		mkdirCmd,
		findCmd,
		infoCmd,
		putCmd,
		getCmd,
		dfCmd,
	},
}

func Execute() error {
	return runWithSignals(os.Args)
}

// runWithSignals runs the app with a context that is cancelled on Ctrl+C or
// SIGTERM, so a running download can save its progress before exiting.
// A second Ctrl+C terminates immediately.
func runWithSignals(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // restore default handling for the next signal
	}()
	return app.Run(ctx, args)
}

func setupClient(cmd *cli.Command) (*terabox.Client, error) {
	cookie, err := util.GetCookie(cmd.Root().String(CookieFileOptName))
	if err != nil {
		return nil, err
	}
	return terabox.NewClient(cookie, nil)
}
