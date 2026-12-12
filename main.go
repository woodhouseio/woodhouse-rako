// Command woodhouse-rako is a woodhouse bridge for Rako lighting (RA, RTC, WA
// and WTC bridges, over UDP and HTTP).
//
// It publishes each Rako room as a woodhouse device: a scene mode, an
// identify service and one light per channel. Bridges are found by broadcast
// discovery and by --host.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/clients"
	"github.com/jimjibone/wh/v2/shared/stores"
	"github.com/jimjibone/woodhouse-rako/house"
	"github.com/jimjibone/woodhouse-rako/rako"
	"github.com/urfave/cli/v2"
)

const version = "0.1.0"

func main() {
	app := &cli.App{
		Name:  "woodhouse-rako",
		Usage: "Bridge Rako lighting into woodhouse",
		Flags: []cli.Flag{
			&cli.PathFlag{
				Name:     "store",
				Usage:    "path to the config storage location",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "addr",
				Usage:    "woodhouse-core server address (host:port)",
				Required: true,
			},
			&cli.StringFlag{
				Name:  "id",
				Usage: "bridge ID",
				Value: "rako",
			},
			&cli.StringSliceFlag{
				Name:  "host",
				Usage: "Rako bridge IP address, in addition to broadcast discovery (repeatable)",
			},
			&cli.BoolFlag{
				Name:  "read-only",
				Usage: "publish state but refuse every control command",
			},
			&cli.BoolFlag{
				Name:    "debug",
				Aliases: []string{"v"},
				Usage:   "enable debug logging",
			},
		},
		Action: run,
	}

	if err := app.Run(os.Args); err != nil {
		log.Fatalln(err)
	}
}

func run(args *cli.Context) error {
	if args.Bool("debug") {
		log.SetOptions(log.WithMinLevel(log.DebugLevel))
	} else {
		log.SetOptions(log.WithMinLevel(log.InfoLevel))
	}

	hosts := args.StringSlice("host")
	for _, h := range hosts {
		if net.ParseIP(h) == nil {
			return fmt.Errorf("--host %q is not an IP address", h)
		}
	}

	// Bridges reply to the source port of a request and broadcast status
	// frames to port 9761, so the one shared socket must be bound to it.
	conn, err := rako.ListenConn(rako.DefaultConnConfig())
	if err != nil {
		return fmt.Errorf("listen on UDP %d: %w", rako.DefaultPort, err)
	}
	defer conn.Close()

	store := stores.NewFSStore(args.Path("store"))
	bridge := bridges.NewBridge(bridges.BridgeConfig{
		ClientConfig: clients.ClientConfig{
			Store:             store,
			ServerAddr:        args.String("addr"),
			ClientID:          args.String("id"),
			ClientName:        "Rako Bridge",
			ClientDescription: "Bridge for integrating Rako lighting with Woodhouse",
			ClientVersion:     version,
		},
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	readOnly := args.Bool("read-only")
	if readOnly {
		log.Infof("read-only: control commands are disabled")
	}
	manager := house.NewManager(house.ManagerConfig{
		Conn:     conn,
		Registry: bridge,
		Hosts:    hosts,
		Options: func(host string) house.BridgeOptions {
			return house.BridgeOptions{Client: rako.ClientConfig{Host: host}, ReadOnly: readOnly}
		},
	})
	managerDone := make(chan struct{})
	go func() {
		defer close(managerDone)
		manager.Run(ctx)
	}()

	go func() {
		<-ctx.Done()
		bridge.Stop()
	}()

	log.Infof("woodhouse-rako %s starting", version)
	err = bridge.Run()
	stop()
	<-managerDone
	return err
}
