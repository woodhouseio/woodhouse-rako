// Command woodhouse-rako is a woodhouse bridge for Rako lighting (RA, RTC, WA
// and WTC bridges, over UDP and HTTP).
//
// It publishes each Rako room as a woodhouse device: a scene mode, an
// identify service and one light per channel. Bridges are found by broadcast
// discovery and by --host.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/clients"
	"github.com/jimjibone/wh/v2/shared/stores"
	"github.com/urfave/cli/v2"
	"github.com/woodhouseio/woodhouse-rako/house"
	"github.com/woodhouseio/woodhouse-rako/rako"
)

// version is set at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

// defaultClientID is the bridge ID used when neither --id nor
// WOODHOUSE_CLIENT_ID is set.
const defaultClientID = "rako"

// Settings are the user-configurable options, matching config_schema in
// woodhouse-client.json. An installed bridge gets them as JSON in
// WOODHOUSE_CLIENT_CONFIG; a command-line flag that is set wins over it.
type Settings struct {
	Host     []string `json:"host"`
	ReadOnly bool     `json:"read_only"`
	Debug    bool     `json:"debug"`
}

// settings resolves the settings: built-in defaults, then
// WOODHOUSE_CLIENT_CONFIG, then flags that were set explicitly.
func settings(c *cli.Context) (Settings, error) {
	var s Settings
	if _, err := clients.DecodeEnvConfig(&s); err != nil {
		return Settings{}, err
	}
	if c.IsSet("host") {
		s.Host = c.StringSlice("host")
	}
	if c.IsSet("read-only") {
		s.ReadOnly = c.Bool("read-only")
	}
	if c.IsSet("debug") {
		s.Debug = c.Bool("debug")
	}
	for _, h := range s.Host {
		if net.ParseIP(h) == nil {
			return Settings{}, fmt.Errorf("host %q is not an IP address", h)
		}
	}
	return s, nil
}

// clientConfig builds the client config from flags, then the installer's
// environment variables. Store is left for the caller.
func clientConfig(c *cli.Context) (clients.ClientConfig, error) {
	cfg := clients.ClientConfig{
		ServerAddr:        c.String("addr"),
		ClientID:          c.String("id"),
		ClientName:        "Rako Bridge",
		ClientDescription: "Bridge for integrating Rako lighting with Woodhouse",
		ClientVersion:     version,
	}
	clients.FromEnv(&cfg)
	if cfg.ServerAddr == "" {
		return cfg, errors.New("--addr or WOODHOUSE_CORE_ADDR is required")
	}
	if cfg.ClientID == "" {
		cfg.ClientID = defaultClientID
	}
	return cfg, nil
}

func main() {
	app := &cli.App{
		Name:   "woodhouse-rako",
		Usage:  "Bridge Rako lighting into woodhouse",
		Flags:  flags(),
		Action: run,
	}

	if err := app.Run(os.Args); err != nil {
		log.Fatalln(err)
	}
}

// flags returns the command-line flags. Defaults for --addr and --id are
// applied in clientConfig so that they cannot override the environment.
func flags() []cli.Flag {
	return []cli.Flag{
		&cli.PathFlag{
			Name:     "store",
			Usage:    "path to the config storage location",
			Required: true,
		},
		&cli.StringFlag{
			Name:  "addr",
			Usage: "woodhouse-core server address (host:port or unix:///path); default $WOODHOUSE_CORE_ADDR",
		},
		&cli.StringFlag{
			Name:  "id",
			Usage: "bridge ID; default $WOODHOUSE_CLIENT_ID, else \"rako\"",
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
	}
}

func run(args *cli.Context) error {
	set, err := settings(args)
	if err != nil {
		return err
	}
	cfg, err := clientConfig(args)
	if err != nil {
		return err
	}

	if set.Debug {
		log.SetOptions(log.WithMinLevel(log.DebugLevel))
	} else {
		log.SetOptions(log.WithMinLevel(log.InfoLevel))
	}

	hosts := set.Host

	// Bridges reply to the source port of a request and broadcast status
	// frames to port 9761, so the one shared socket must be bound to it.
	conn, err := rako.ListenConn(rako.DefaultConnConfig())
	if err != nil {
		return fmt.Errorf("listen on UDP %d: %w", rako.DefaultPort, err)
	}
	defer conn.Close()

	store := stores.NewFSStore(args.Path("store"))
	cfg.Store = store
	bridge := bridges.NewBridge(bridges.BridgeConfig{ClientConfig: cfg})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	readOnly := set.ReadOnly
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
