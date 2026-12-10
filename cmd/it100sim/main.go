// Command it100sim simulates a DSC IT-100 over TCP, so dscd and other
// software can be developed and tried without a panel.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
	"github.com/spf13/cobra"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "it100sim:", err)
		os.Exit(1)
	}
}

type options struct {
	listen  string
	control string
	code    string
	labels  map[string]string
	quiet   bool
}

func newRootCmd() *cobra.Command {
	o := &options{}
	cmd := &cobra.Command{
		Use:   "it100sim",
		Short: "Simulate a DSC IT-100 over TCP",
		Long: `it100sim simulates a DSC IT-100 with one partition and 64 zones, and
serves it over TCP. Point dscd at it with tcp.address (or --address):

  it100sim --label 1="Front Door" --label 3="Back Door"
  dscd serve --address 127.0.0.1:53282

Type commands on stdin to make things happen on the "panel" (try help).
With --control, the same commands are accepted over TCP, one per line,
for scripts:  echo "open 3" | nc -q1 127.0.0.1 53283

The simulator acknowledges every command, answers status and label
requests, and arms and disarms partition 1 (access code --code). It
accepts one client at a time; a new one replaces the old.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return run(ctx, o, cmd.InOrStdin(), cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.listen, "listen", "127.0.0.1:53282", "address to serve the IT-100 on")
	f.StringVar(&o.control, "control", "", "address to accept commands on, e.g. 127.0.0.1:53283 (off by default)")
	f.StringVar(&o.code, "code", it100test.DefaultAccessCode, "the access code that arms and disarms")
	f.StringToStringVar(&o.labels, "label", nil, `a label, as number=text: zones 1-64, partitions 101-108, users 120-151 (repeatable)`)
	f.BoolVar(&o.quiet, "quiet", false, "don't log the commands the client sends")
	return cmd
}

func run(ctx context.Context, o *options, stdin io.Reader, stderr io.Writer) error {
	logger := log.New(stderr, "", log.Ltime)
	sim := it100test.New()
	sim.SetAccessCode(o.code)
	for k, v := range o.labels {
		n, err := strconv.Atoi(k)
		if err != nil || n < 1 || n > 255 {
			return fmt.Errorf("--label %s=%s: the number must be 1-255", k, v)
		}
		sim.SetLabel(n, v)
	}
	if !o.quiet {
		sim.OnReceive(func(m protocol.Message) { logger.Printf("<- %v", m) })
	}

	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	logger.Printf("IT-100 on %s (access code %s)", ln.Addr(), redact(o.code))
	go serveIT100(ctx, ln, sim, logger)

	con := &console{sim: sim}
	if o.control != "" {
		cl, err := net.Listen("tcp", o.control)
		if err != nil {
			return err
		}
		defer cl.Close()
		logger.Printf("commands on %s", cl.Addr())
		go serveControl(ctx, cl, con, logger)
	}

	// The console. When stdin ends (e.g. running in the background), keep
	// serving until interrupted.
	go func() {
		sc := bufio.NewScanner(stdin)
		for sc.Scan() {
			out, err := con.exec(sc.Text())
			switch {
			case errors.Is(err, errQuit):
				syscall.Kill(os.Getpid(), syscall.SIGTERM)
				return
			case err != nil:
				fmt.Fprintln(stderr, "error:", err)
			case out != "":
				fmt.Fprintln(stderr, out)
			}
		}
	}()
	<-ctx.Done()
	logger.Print("stopping")
	return nil
}

// redact hides an access code in the log, except its length.
func redact(code string) string {
	if code == it100test.DefaultAccessCode {
		return "is the default"
	}
	return fmt.Sprintf("set, %d digits", len(code))
}

// serveIT100 connects each TCP client to the simulator.
func serveIT100(ctx context.Context, ln net.Listener, sim *it100test.Sim, logger *log.Logger) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s, err := sim.Dial(ctx)
		if err != nil {
			c.Close()
			continue
		}
		logger.Printf("client connected from %s", c.RemoteAddr())
		go func() {
			io.Copy(s, c)
			s.Close()
		}()
		go func() {
			io.Copy(c, s)
			c.Close()
			logger.Printf("client %s disconnected", c.RemoteAddr())
		}()
	}
}

// serveControl runs console commands from TCP clients, answering each
// line with "ok", a result, or "error: ...".
func serveControl(ctx context.Context, ln net.Listener, con *console, logger *log.Logger) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			stop := context.AfterFunc(ctx, func() { c.Close() })
			defer stop()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				out, err := con.exec(sc.Text())
				switch {
				case errors.Is(err, errQuit):
					return
				case err != nil:
					fmt.Fprintln(c, "error:", err)
				case out == "":
					fmt.Fprintln(c, "ok")
				default:
					fmt.Fprintln(c, out)
				}
			}
		}()
	}
}
