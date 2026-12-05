package commands

import (
	"context"
	"fmt"
	"tbc/internal/runner"
	"tbc/internal/terabox"
	"tbc/internal/util"
	"time"

	"github.com/urfave/cli/v3"
)

const getCmdName = "get"

var getCmd = &cli.Command{
	Name:      getCmdName,
	Usage:     "Download files or directories (recursively) from TeraBox",
	UsageText: fmt.Sprintf("%s %s [options] FILE|DIR [FILE|DIR...]", CliName, getCmdName),
	Action:    getAction,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:        "destination",
			Aliases:     []string{"d"},
			Usage:       "Local destination directory",
			Value:       ".",
			HideDefault: true,
		},
		&cli.IntFlag{
			Name:    "split",
			Aliases: []string{"n"},
			Usage:   "Download a file using N connections (Possible: 1-16)",
			Value:   5,
			Validator: func(arg int64) error {
				if arg < 1 || arg > 16 {
					return fmt.Errorf("--split option must be 1-16")
				}
				return nil
			},
		},
		&cli.StringFlag{
			Name:    "chunk-size",
			Aliases: []string{"s"},
			Usage:   "Split size (1k = 1024, 1M = 1048576)",
			Value:   "50M",
			Validator: func(arg string) error {
				_, err := util.ParseChunkSize(arg)
				return err
			},
		},
		&cli.IntFlag{
			Name:  "retries",
			Usage: "Retry a failing chunk up to N times in a row before giving up on the file",
			Value: 10,
			Validator: func(arg int64) error {
				if arg < 0 {
					return fmt.Errorf("--retries must not be negative")
				}
				return nil
			},
		},
		&cli.DurationFlag{
			Name:  "stall-timeout",
			Usage: "Reconnect when no data arrives for this long",
			Value: 60 * time.Second,
		},
		&cli.BoolFlag{
			Name:  "no-resume",
			Usage: "Ignore partial downloads and existing files; download everything again",
		},
	},
	UseShortOptionHandling: true,
}

func getAction(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() < 1 {
		cli.ShowSubcommandHelp(cmd)
		return fmt.Errorf("Invalid arguments")
	}

	// Create TeraBox client
	client, err := setupClient(cmd)
	if err != nil {
		return err
	}

	chunkSize, _ := util.ParseChunkSize(cmd.String("chunk-size"))
	opts := terabox.DownloadOptions{
		DownloadChunkSize: chunkSize,
		MaxConcurrency:    cmd.Int("split"),
		Retries:           int(cmd.Int("retries")),
		StallTimeout:      cmd.Duration("stall-timeout"),
		NoResume:          cmd.Bool("no-resume"),
	}
	return runner.Download(ctx, client, cmd.Args().Slice(), cmd.String("destination"), &opts)
}
