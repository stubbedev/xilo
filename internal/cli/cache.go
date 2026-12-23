package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/push"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// adminServer/adminToken are the shared --server/--token flags for admin
// commands (cache, token, gc). --server forces remote API mode.
var adminServer, adminToken string

// splitRef splits an "account/name" cache reference. A bare name comes back
// with an empty account for the caller to resolve.
//
// It deliberately does not fall back to an account called "default": that
// fallback meant `xilo cache create mycache` silently created an
// *organization* named "default", which then sat in the dashboard next to real
// accounts forever.
func splitRef(s string) (account, name string) {
	if before, after, ok := strings.Cut(s, "/"); ok {
		return before, after
	}
	return "", s
}

// resolveAdminRef qualifies a cache reference for an admin command: an
// explicit "account/name" passes through, a bare name is resolved against the
// token's own account (remote) or the instance's single account (local).
func resolveAdminRef(apic *apiClient, db *store.DB, ref string) (account, name string, err error) {
	account, name = splitRef(ref)
	if name == "" {
		return "", "", errors.New("no cache name given")
	}
	if account != "" {
		return account, name, nil
	}
	if apic != nil {
		who, werr := apic.whoami()
		if werr != nil {
			return "", "", fmt.Errorf("resolving %q: %w — write it as <account>/%s", ref, werr, ref)
		}
		if who.Account == "" {
			return "", "", fmt.Errorf("this token is instance-wide, so it names no account — write the cache as <account>/%s", ref)
		}
		return who.Account, name, nil
	}
	account, err = db.ResolveAccount()
	if err != nil {
		return "", "", err
	}
	return account, name, nil
}

// addAdminFlags registers the remote-mode flags on an admin command.
func addAdminFlags(c *cobra.Command) *cobra.Command {
	c.PersistentFlags().StringVar(&adminServer, "server", "", "manage a remote server via its API (default: local DB if present)")
	c.PersistentFlags().StringVar(&adminToken, "token", "", "admin token for --server (env XILO_TOKEN)")
	return c
}

func cacheCmd() *cobra.Command {
	c := &cobra.Command{Use: "cache", Short: "Manage caches"}
	c.AddCommand(cacheCreateCmd(), cacheListCmd(), cacheInfoCmd(),
		cacheConfigureCmd(), cacheRotateCmd(), cacheDestroyCmd())
	return addAdminFlags(c)
}

// localServer reports whether this box runs (or is being set up to run) a xilo
// server, i.e. whether an admin command may create the data dir. Without this
// a client machine with no saved login got a stray ./data/xilo.db from a
// read-only command like `xilo cache list`.
func localServer(cfg *config.Config) bool {
	if cfg.Database.URL != "" || os.Getenv(config.EnvDataDir) != "" {
		return true // Postgres or an env-configured deployment
	}
	if _, err := os.Stat(cfg.DBPath()); err == nil {
		return true // the DB is already here
	}
	return configFile().path != "" // a config file means "server lives here"
}

// openDB opens the metadata DB directly for one-shot admin commands.
// ponytail: rare manual op; busy_timeout covers the brief overlap with a
// running server. Concurrent *pushes* all go through the single server process.
func openDB() (*config.Config, *store.DB, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, nil, err
	}
	if !localServer(cfg) {
		return nil, nil, fmt.Errorf("no xilo server on this machine (no %s, no %s). "+
			"Manage a remote one with --server <url> or `xilo login <url>`, "+
			"or run this where the server's config lives", localConfigFile, cfg.DBPath())
	}
	if err := os.MkdirAll(cfg.DataDir, dataDirMode); err != nil {
		return nil, nil, err
	}
	db, err := openStore(cfg)
	if err != nil {
		return nil, nil, err
	}
	return cfg, db, nil
}

func cacheCreateCmd() *cobra.Command {
	var private bool
	var priority int
	var storageName string
	c := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a cache (generates its signing key)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			apic, cfg, db, err := adminTarget(adminServer, adminToken)
			if err != nil {
				return err
			}
			ns, name, err := resolveAdminRef(apic, db, args[0])
			if err != nil {
				return err
			}
			if apic != nil {
				var ca api.Cache
				if err := apic.do(http.MethodPost, api.RouteCaches,
					api.CreateCacheReq{Account: ns, Name: name, Storage: storageName, Public: !private, Priority: priority}, &ca); err != nil {
					return err
				}
				printCacheCreated(apic.base, ca.Account+"/"+ca.Name, ca.PubKey)
				return nil
			}
			defer db.Close()
			st := storageName
			if st == "" {
				st = cfg.DefaultStorage
			}
			if _, ok := cfg.StorageMap()[st]; !ok {
				return fmt.Errorf("unknown storage backend %q", st)
			}
			ca, err := db.CreateCache(ns, name, !private, priority)
			if err != nil {
				return err
			}
			if st != ca.Storage {
				if err := db.SetCacheStorage(ca.ID, st); err != nil {
					return err
				}
			}
			printCacheCreated(cfg.BaseURL, ca.Ref(), ca.PubKey)
			return nil
		},
	}
	c.Flags().BoolVar(&private, "private", false, "require a token to pull")
	c.Flags().IntVar(&priority, "priority", 40, "substituter priority (lower = preferred)")
	c.Flags().StringVar(&storageName, "storage", "", "blob backend for this cache (default: server default_storage)")
	return c
}

func printCacheCreated(baseURL, ref, pubkey string) {
	fmt.Printf("%s cache %s\n\n", styleOK("created"), styleAccent(push.Printable(ref)))
	fmt.Println(styleDim("Add to nix.conf:"))
	fmt.Printf("  substituters = %s\n", api.CacheURL(baseURL, push.Printable(ref)))
	fmt.Printf("  trusted-public-keys = %s\n", push.Printable(pubkey))
}

func cacheListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			apic, _, db, err := adminTarget(adminServer, adminToken)
			if err != nil {
				return err
			}
			var rows []api.Cache
			if apic != nil {
				if err := apic.do(http.MethodGet, api.RouteCaches, nil, &rows); err != nil {
					return err
				}
			} else {
				defer db.Close()
				caches, err := db.ListCaches()
				if err != nil {
					return err
				}
				for i := range caches {
					rows = append(rows, apiCacheRow(&caches[i]))
				}
			}
			trows := make([][]string, 0, len(rows))
			for _, ca := range rows {
				trows = append(trows, []string{
					push.Printable(ca.Account + "/" + ca.Name), visibility(ca.Public), push.Printable(ca.Storage),
					strconv.Itoa(ca.Priority), push.Printable(ca.PubKey),
				})
			}
			fmt.Println(renderTable([]string{"CACHE", "VISIBILITY", "STORAGE", "PRIO", "PUBLIC KEY"}, trows))
			return nil
		},
	}
}

// apiCacheRow converts a store cache to the wire shape for shared printing.
func apiCacheRow(c *store.Cache) api.Cache {
	return api.Cache{
		Account: c.Account, Name: c.Name, Storage: c.Storage, Public: c.Public, Priority: c.Priority,
		Retention: c.Retention, MaxBytes: c.MaxBytes, PubKey: c.PubKey, Created: c.Created,
	}
}

func visibility(public bool) string {
	if public {
		return "public"
	}
	return "private"
}

func cacheInfoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "info <name>",
		Short: "Show a cache's settings and stats",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			apic, cfg, db, err := adminTarget(adminServer, adminToken)
			if err != nil {
				return err
			}
			ns, cname, err := resolveAdminRef(apic, db, args[0])
			if err != nil {
				return err
			}
			var d api.CacheDetail
			base := cfg.BaseURL
			if apic != nil {
				if err := apic.do(http.MethodGet, api.Link(api.RouteCache, ns, cname), nil, &d); err != nil {
					return err
				}
				base = apic.base
			} else {
				defer db.Close()
				ca, err := db.GetCache(context.Background(), ns, cname)
				if err != nil {
					return err
				}
				st, err := db.CacheStats(ca.ID)
				if err != nil {
					return err
				}
				d = api.CacheDetail{Cache: apiCacheRow(ca), Paths: st.Paths, Chunks: st.Chunks,
					LogicalBytes: st.LogicalBytes, PhysicalBytes: st.PhysicalBytes}
			}
			name := push.Printable(d.Account + "/" + d.Name)
			fmt.Printf("name:        %s\n", name)
			fmt.Printf("visibility:  %s\n", visibility(d.Public))
			fmt.Printf("storage:     %s\n", push.Printable(d.Storage))
			fmt.Printf("priority:    %d\n", d.Priority)
			fmt.Printf("retention:   %s\n", retentionStr(d.Retention))
			fmt.Printf("max size:    %s\n", capStr(d.MaxBytes))
			fmt.Printf("public key:  %s\n", push.Printable(d.PubKey))
			fmt.Printf("substituter: %s\n", api.CacheURL(base, name))
			fmt.Printf("paths:       %d\n", d.Paths)
			fmt.Printf("chunks:      %d\n", d.Chunks)
			fmt.Printf("logical:     %d bytes\n", d.LogicalBytes)
			fmt.Printf("physical:    %d bytes (compressed, deduped)\n", d.PhysicalBytes)
			return nil
		},
	}
}

func retentionStr(sec int64) string {
	if sec <= 0 {
		return "global default"
	}
	return (time.Duration(sec) * time.Second).String()
}

func cacheConfigureCmd() *cobra.Command {
	var priority int
	var public, private bool
	var retention time.Duration
	var maxSize string
	c := &cobra.Command{
		Use:   "configure <name>",
		Short: "Change a cache's visibility, priority, retention, or storage cap",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			apic, _, db, err := adminTarget(adminServer, adminToken)
			if err != nil {
				return err
			}
			// Build the partial update from the flags actually given.
			var req api.ConfigureCacheReq
			if public {
				t := true
				req.Public = &t
			}
			if private {
				f := false
				req.Public = &f
			}
			if cmd.Flags().Changed("priority") {
				req.Priority = &priority
			}
			if cmd.Flags().Changed("retention") {
				secs := int64(retention.Seconds())
				req.Retention = &secs
			}
			if cmd.Flags().Changed("max-size") {
				b, err := config.ParseBytes(maxSize)
				if err != nil {
					return err
				}
				req.MaxBytes = &b
			}
			ns, cname, err := resolveAdminRef(apic, db, args[0])
			if err != nil {
				return err
			}
			var ca api.Cache
			if apic != nil {
				if err := apic.do(http.MethodPatch, api.Link(api.RouteCache, ns, cname), req, &ca); err != nil {
					return err
				}
			} else {
				defer db.Close()
				cur, err := db.GetCache(context.Background(), ns, cname)
				if err != nil {
					return err
				}
				ca = apiCacheRow(cur)
				if req.Public != nil {
					ca.Public = *req.Public
				}
				if req.Priority != nil {
					ca.Priority = *req.Priority
				}
				if req.Retention != nil {
					ca.Retention = *req.Retention
				}
				if req.MaxBytes != nil {
					ca.MaxBytes = *req.MaxBytes
				}
				if err := db.UpdateCache(cur.ID, ca.Public, ca.Priority, ca.Retention, ca.MaxBytes); err != nil {
					return err
				}
			}
			fmt.Printf("updated %s: %s priority=%d retention=%s max=%s\n",
				push.Printable(ca.Name), visibility(ca.Public), ca.Priority, retentionStr(ca.Retention), capStr(ca.MaxBytes))
			return nil
		},
	}
	c.Flags().BoolVar(&public, "public", false, "make the cache public")
	c.Flags().BoolVar(&private, "private", false, "make the cache private")
	c.Flags().IntVar(&priority, "priority", 40, "substituter priority")
	c.Flags().DurationVar(&retention, "retention", 0, "per-cache retention window (0 = global default)")
	c.Flags().StringVar(&maxSize, "max-size", "", "per-cache storage cap, e.g. 50GB (0 = unlimited)")
	return c
}

func capStr(b int64) string {
	if b <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d bytes", b)
}

func cacheRotateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rotate <name>",
		Short: "Generate a fresh signing key (invalidates the old trusted-public-key)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			apic, _, db, err := adminTarget(adminServer, adminToken)
			if err != nil {
				return err
			}
			ns, cname, err := resolveAdminRef(apic, db, args[0])
			if err != nil {
				return err
			}
			var name, pubkey string
			if apic != nil {
				var ca api.Cache
				if err := apic.do(http.MethodPost, api.Link(api.RouteCacheRotate, ns, cname), nil, &ca); err != nil {
					return err
				}
				name, pubkey = ca.Account+"/"+ca.Name, ca.PubKey
			} else {
				defer db.Close()
				ca, err := db.GetCache(context.Background(), ns, cname)
				if err != nil {
					return err
				}
				nc, err := db.RotateKey(context.Background(), ca.ID)
				if err != nil {
					return err
				}
				name, pubkey = nc.Ref(), nc.PubKey
			}
			fmt.Printf("rotated key for %s. Update trusted-public-keys everywhere:\n  %s\n", push.Printable(name), push.Printable(pubkey))
			return nil
		},
	}
}

func cacheDestroyCmd() *cobra.Command {
	var yes bool
	c := &cobra.Command{
		Use:   "destroy <name>",
		Short: "Delete a cache and its paths (chunks reclaimed on next GC)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return fmt.Errorf("refusing to destroy %q without --yes", args[0])
			}
			apic, _, db, err := adminTarget(adminServer, adminToken)
			if err != nil {
				return err
			}
			ns, cname, err := resolveAdminRef(apic, db, args[0])
			if err != nil {
				return err
			}
			if apic != nil {
				if err := apic.do(http.MethodDelete, api.Link(api.RouteCache, ns, cname), nil, nil); err != nil {
					return err
				}
			} else {
				defer db.Close()
				ca, err := db.GetCache(context.Background(), ns, cname)
				if err != nil {
					return err
				}
				if err := db.DeleteCache(ca.ID); err != nil {
					return err
				}
			}
			fmt.Printf("destroyed cache %s\n", ns+"/"+cname)
			return nil
		},
	}
	c.Flags().BoolVar(&yes, "yes", false, "confirm destruction")
	return c
}

// openStorages builds every configured blob backend by name.
func openStorages(cfg *config.Config) (map[string]storage.Storage, error) {
	sts := map[string]storage.Storage{}
	for name, sc := range cfg.StorageMap() {
		st, err := storage.New(sc)
		if err != nil {
			return nil, fmt.Errorf("storage %s: %w", name, err)
		}
		sts[name] = st
	}
	return sts, nil
}

// openStore opens the configured metadata DB: PostgreSQL when database.url is
// set, else the SQLite file (honoring commit durability).
func openStore(cfg *config.Config) (*store.DB, error) {
	var db *store.DB
	var err error
	switch {
	case cfg.Database.URL != "":
		db, err = store.OpenPostgres(cfg.Database.URL)
	case cfg.Durability == config.DurabilityFull:
		db, err = store.OpenDurable(cfg.DBPath())
	default:
		db, err = store.Open(cfg.DBPath())
	}
	if err != nil {
		return nil, err
	}
	if err := db.SetSalt(cfg.Database.Salt); err != nil {
		db.Close()
		return nil, err
	}
	if err := db.SetKeyHost(cfg.KeyHost()); err != nil {
		db.Close()
		return nil, err
	}
	db.SetSingleTenant(!cfg.SelfService)
	return db, nil
}
