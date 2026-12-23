package cli

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/push"
)

func useCmd() *cobra.Command {
	var url, token string
	var remove, makeDefault bool
	c := &cobra.Command{
		Use:   "use <account>/<cache>",
		Short: "Configure local Nix to use a cache (nix.conf + netrc)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			url, token = resolveServer(url, token)
			if url == "" {
				return errNoServer
			}
			cache, err := resolveRef(url, token, args[0])
			if err != nil {
				return err
			}

			addr, err := newCacheAddr(url, cache)
			if err != nil {
				return err
			}
			if remove {
				if err := removeFromNixConf(addr); err != nil {
					return err
				}
				fmt.Printf("removed %s from nix.conf\n", addr.substituter())
				return nil
			}

			cfg, err := fetchCacheConfig(cmd.Context(), url, cache, token)
			if err != nil {
				return err
			}
			if err := addToNixConf(addr, cfg.PublicKey); err != nil {
				return err
			}
			fmt.Printf("added %s to nix.conf\n", addr.substituter())

			if !cfg.Public {
				if token == "" {
					fmt.Println("note: private cache — run `xilo login <url> --token <tok>` so a pull token can be written to ~/.netrc")
				} else if err := updateNetrc(url, token); err != nil {
					return err
				} else {
					fmt.Println("added pull token to ~/.netrc")
				}
			}
			if makeDefault {
				cc := loadClientConfig()
				name := profileFlag
				if name == "" {
					name = cc.Default
				}
				if name == "" {
					name = defaultProfile
				}
				if cc.Servers == nil {
					cc.Servers = map[string]serverProfile{}
				}
				p := cc.Servers[name]
				if p.URL == "" {
					p.URL = strings.TrimRight(url, "/")
				}
				p.Cache = cache
				cc.Servers[name] = p
				if cc.Default == "" {
					cc.Default = name
				}
				if err := saveClientConfig(cc); err != nil {
					return err
				}
				fmt.Printf("%s %s is now the default push target\n", styleOK("saved:"), cache)
			}
			return nil
		},
	}
	c.Flags().StringVar(&url, "url", "", "server base URL (env XILO_URL / saved login)")
	c.Flags().StringVar(&token, "token", "", "pull token (env XILO_TOKEN / saved login)")
	c.Flags().BoolVar(&remove, "remove", false, "remove the cache from nix.conf instead of adding it")
	c.Flags().BoolVar(&makeDefault, "default", false, "also save as the default push target for `xilo push <paths>`")
	c.Flags().StringVarP(&profileFlag, "profile", "p", "", "saved server profile to use")
	return c
}

// cacheConfigTimeout bounds the one small request behind use and status. A var
// so a test need not wait for it.
var cacheConfigTimeout = 30 * time.Second

func fetchCacheConfig(ctx context.Context, url, cache, token string) (*api.ConfigResp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.CacheLink(url, cache, api.RoutePushConfig), nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set(api.HeaderAuthorization, api.BearerPrefix+token)
	}
	resp, err := (&http.Client{Timeout: cacheConfigTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch cache config: %s", push.Printable(resp.Status))
	}
	var cfg api.ConfigResp
	if err := push.DecodeJSON(resp.Body, push.MaxJSONResp, &cfg); err != nil {
		return nil, fmt.Errorf("fetch cache config: %w", err)
	}
	if !narinfo.ValidPublicKey(cfg.PublicKey) {
		return nil, fmt.Errorf("fetch cache config: %s announced a malformed public key %q", cache, cfg.PublicKey)
	}
	return &cfg, nil
}
