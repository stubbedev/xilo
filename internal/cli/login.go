package cli

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

func sendsCleartext(server string) bool {
	id, ok := parseServer(server)
	return ok && id.scheme == "http" && id.host != "localhost" && !net.ParseIP(id.host).IsLoopback()
}

func loginCmd() *cobra.Command {
	var token, name, cache string
	var makeDefault bool
	c := &cobra.Command{
		Use:   "login <url>",
		Short: "Save a server profile for push/use (~/.config/xilo/config.yaml)",
		Long: "Save a server URL + token as a named profile. The first profile (or one\n" +
			"saved with --default) becomes the default for push/use/cache commands;\n" +
			"pick another with --profile.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if token == "" {
				token = os.Getenv(envToken)
			}
			cc := loadClientConfig()
			if cc.Servers == nil {
				cc.Servers = map[string]serverProfile{}
			}
			p := cc.Servers[name]
			newURL := strings.TrimRight(args[0], "/")
			if token == "" && p.Token != "" && !sameServer(p.URL, newURL) {
				// The saved token is a credential for the old server; keeping
				// it would send it to the new one on every later command.
				p.Token = ""
				fmt.Fprintln(os.Stderr, styleDim("note: dropped the token saved for "+p.URL+" — pass --token to save one for "+newURL))
			}
			p.URL = newURL
			// A token sent over plain HTTP to a non-local host travels in
			// cleartext (Authorization: Bearer). Warn; don't block (local dev).
			if token != "" && sendsCleartext(p.URL) {
				fmt.Fprintln(os.Stderr, styleDim("warning: http:// sends your token in cleartext — use https:// for remote servers"))
			}
			if token != "" {
				p.Token = token
			}
			if cache != "" {
				// Resolve a bare name now, while the server is reachable and
				// the token is at hand, so the saved default is a full
				// account/cache and every later push needs no round trip.
				ref, err := resolveRef(p.URL, token, cache)
				if err != nil {
					return err
				}
				p.Cache = ref
			}
			cc.Servers[name] = p
			if makeDefault || cc.Default == "" {
				cc.Default = name
			}
			if err := saveClientConfig(cc); err != nil {
				return err
			}
			fmt.Printf("%s profile %q → %s\n", styleOK("saved"), name, p.URL)
			if cc.Default == name {
				fmt.Println(styleDim("this is the default profile"))
			}
			return nil
		},
	}
	c.Flags().StringVar(&token, "token", "", "token to save (env XILO_TOKEN)")
	c.Flags().StringVar(&name, "name", defaultProfile, "profile name")
	c.Flags().StringVar(&cache, "cache", "", "default push/use target on this server (ns/cache)")
	c.Flags().BoolVar(&makeDefault, "default", false, "make this the default profile")
	return c
}
