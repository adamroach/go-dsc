// Command dsc controls a DSC alarm panel through dscd's gRPC API.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	dscv1 "github.com/adamroach/go-dsc/api/dsc/v1"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const defaultServer = "127.0.0.1:53281"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := newRootCmd().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "dsc:", explain(err))
		os.Exit(1)
	}
}

// globals holds the root command's flags.
type globals struct {
	server    string
	tokenFile string
	tls       bool
	caFile    string
	json      bool
	timeout   time.Duration
}

func newRootCmd() *cobra.Command {
	g := &globals{}
	root := &cobra.Command{
		Use:   "dsc",
		Short: "Control a DSC alarm panel through dscd",
		Long: `dsc talks to dscd's gRPC API to show and control a DSC alarm panel.

Settings come from flags or the environment:
  DSC_SERVER      dscd's gRPC address (--server, default ` + defaultServer + `)
  DSC_TOKEN       the API token (or --token-file / DSC_TOKEN_FILE)
  DSC_TLS=1       connect with TLS (--tls)

Partitions can be given by number or by name.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	f := root.PersistentFlags()
	f.StringVar(&g.server, "server", env("DSC_SERVER", defaultServer), "dscd gRPC address")
	f.StringVar(&g.tokenFile, "token-file", os.Getenv("DSC_TOKEN_FILE"), "file holding the API token (or set DSC_TOKEN)")
	f.BoolVar(&g.tls, "tls", os.Getenv("DSC_TLS") == "1", "connect with TLS")
	f.StringVar(&g.caFile, "ca-file", "", "CA certificate to trust for TLS, instead of the system's")
	f.BoolVar(&g.json, "json", false, "print JSON")
	f.DurationVar(&g.timeout, "timeout", 20*time.Second, "how long to wait for each request")

	root.AddCommand(
		newStatusCmd(g), newZonesCmd(g), newActivityCmd(g), newWatchCmd(g),
		newArmCmd(g), newDisarmCmd(g), newKeysCmd(g), newPanicCmd(g), newOutputCmd(g),
		newVersionCmd(),
	)
	return root
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// client connects to dscd. The returned context carries the token.
type client struct {
	dscv1.PanelServiceClient
	conn *grpc.ClientConn
	g    *globals
	md   metadata.MD
	out  io.Writer
}

func dial(g *globals) (*client, error) {
	token := os.Getenv("DSC_TOKEN")
	if g.tokenFile != "" {
		b, err := os.ReadFile(g.tokenFile)
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(b))
	}
	creds := insecure.NewCredentials()
	if g.tls {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if g.caFile != "" {
			pem, err := os.ReadFile(g.caFile)
			if err != nil {
				return nil, err
			}
			cfg.RootCAs = x509.NewCertPool()
			if !cfg.RootCAs.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("%s: no certificates", g.caFile)
			}
		}
		creds = credentials.NewTLS(cfg)
	}
	conn, err := grpc.NewClient(g.server, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, err
	}
	c := &client{PanelServiceClient: dscv1.NewPanelServiceClient(conn), conn: conn, g: g}
	if token != "" {
		c.md = metadata.Pairs("authorization", "Bearer "+token)
	}
	return c, nil
}

// ctx returns a context for one request, with the token and timeout.
func (c *client) ctx(parent context.Context) (context.Context, context.CancelFunc) {
	ctx := metadata.NewOutgoingContext(parent, c.md)
	return context.WithTimeout(ctx, c.g.timeout)
}

// stream returns a context for a stream: with the token, without a timeout.
func (c *client) stream(parent context.Context) context.Context {
	return metadata.NewOutgoingContext(parent, c.md)
}

// run connects and calls f.
func run(g *globals, f func(ctx context.Context, c *client) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		c, err := dial(g)
		if err != nil {
			return err
		}
		c.out = cmd.OutOrStdout()
		defer c.conn.Close()
		return f(cmd.Context(), c)
	}
}

// state fetches the panel state.
func (c *client) state(parent context.Context) (*dscv1.State, error) {
	ctx, cancel := c.ctx(parent)
	defer cancel()
	r, err := c.GetState(ctx, &dscv1.GetStateRequest{})
	return r.GetState(), err
}

// partition resolves a partition number or name.
func (c *client) partition(ctx context.Context, arg string) (*dscv1.Partition, error) {
	s, err := c.state(ctx)
	if err != nil {
		return nil, err
	}
	n, numErr := strconv.Atoi(arg)
	var names []string
	for _, p := range s.GetPartitions() {
		if (numErr == nil && int(p.GetNumber()) == n) || strings.EqualFold(p.GetName(), arg) {
			return p, nil
		}
		names = append(names, fmt.Sprintf("%d (%s)", p.GetNumber(), p.GetName()))
	}
	return nil, fmt.Errorf("no partition %q; the panel has %s", arg, strings.Join(names, ", "))
}

// explain turns gRPC errors into advice.
func explain(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return err.Error()
	}
	switch st.Code() {
	case codes.Unauthenticated:
		return "dscd needs a token: set DSC_TOKEN or use --token-file"
	case codes.Unavailable:
		if strings.Contains(st.Message(), "IT-100") {
			return st.Message()
		}
		return "can't reach dscd (is it running, with grpc.listen set? see --server): " + st.Message()
	case codes.DeadlineExceeded:
		return "timed out: " + st.Message()
	}
	return st.Message()
}

// printJSON prints a proto message as one line of JSON.
func printJSON(w io.Writer, m proto.Message) error {
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}

// readCode reads an access code: from file, else from the terminal without
// echo, else one line from stdin.
func readCode(cmd *cobra.Command, file string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		return strings.TrimSpace(string(b)), err
	}
	if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(cmd.ErrOrStderr(), "Access code: ")
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return "", fmt.Errorf("reading the access code from stdin: %w", err)
	}
	return strings.TrimSpace(line), nil
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			version, rev := "(unknown)", ""
			if bi, ok := debug.ReadBuildInfo(); ok {
				version = bi.Main.Version
				for _, s := range bi.Settings {
					if s.Key == "vcs.revision" {
						rev = " " + s.Value
					}
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "dsc %s%s\n", version, rev)
		},
	}
}
