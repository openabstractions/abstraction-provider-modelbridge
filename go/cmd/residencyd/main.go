// Command residencyd is model residency (oa:residency): it holds model
// memory and lends it to engine providers through
// abstraction.storage/loan@1 (provider kit CONTRACT.md KIT-MR1..KIT-MR15;
// architect rulings 2026-11-23, A, and 2026-11-24, 1 to 4). Sections are
// lent as mappings; with --hold card:N, the weights of a GGUF model are held
// in that adapter's device memory and lent as read-only device parts beside
// a file-backed mapping (KIT-MR9, KIT-MR10). It resolves a storage manifest
// id through the same projection of local stores modelbridged lends from
// (MODELBRIDGE-L19), and no path it reads leaves it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/openabstractions/abstraction-identity/listen"
	res "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-facade/go-core/bootstrap"
	"github.com/openabstractions/abstraction-provider-kit/go/modelplace"
	"github.com/openabstractions/abstraction-provider-kit/go/providerhost"
	"github.com/openabstractions/abstraction-provider-kit/go/residency"
	"github.com/openabstractions/abstraction-resource/go/gpufault"
	rightsclient "github.com/openabstractions/abstraction-rights/go/client"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	"github.com/openabstractions/abstraction-storage/go/modelpack"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
)

const usage = `residencyd holds model memory and lends it to the engine providers this
installation registers, as read-only memory sections their engines map and,
with --hold card:N, as read-only device memory their engines import.
A model is filled once and stays in memory after its last loan ends, until
its memory holding is asked back or residencyd exits.

Usage:
  residencyd serve [--endpoint NAME] --state DIR [--borrower-program PATH]...
                   [--hold memory] [--hold card:N] [--resource-endpoint NAME]
                   [--model-store DIR] [--config FILE]... [--home DIR]
  residencyd help

Commands:
  serve      answer abstraction.storage/loan@1 (Borrow, Return, Loans) and
             abstraction.facade/endpoint@2 Describe on the identity-bound
             local endpoint NAME until interrupted
  help       print this help (also -h, --help, or no arguments)

Options:
  --endpoint NAME          local endpoint; default residency, the per-account
                           \\.\pipe\openabstractions-user-<SID>-residency on
                           Windows and a socket in a per-account directory
                           elsewhere. Absolute paths and full named pipes are
                           used verbatim.
  --state DIR              this provider's own state directory; OA's span
                           records of filled models live in it when there
                           is no model store
  --borrower-program P     absolute path of an engine provider granted
                           abstraction.storage/borrow; repeatable. The default
                           is modelhostd and pytorchd beside residencyd.
  --hold RESOURCE          an abstraction.resource resource this lender holds;
                           repeatable, at most one memory and one card:N.
                           memory counts each model's sections in one lease;
                           without it no section is counted. card:N names the
                           adapter device parts are allocated on, and counts
                           each model's allocations in one lease; without it
                           every model is lent from memory
  --resource-endpoint N    the resource service; default the account's own
  --model-store DIR        OA's model store; a part it holds an admitted
                           package of is filled from the package; default the
                           model store beside the account's job store
  --config FILE            a store configuration abstraction-storage-over-local-stores
                           reads, JSON; repeatable, and their stores join;
                           default $INVENTORYD_CONFIG
  --home DIR               read this directory as the user's home

Rights: a borrower must match the installed program list and signature policy,
and Rights must allow abstraction.storage/borrow for its exact model:<manifest id>.
residencyd holds abstraction.resource/hold and abstraction.resource/lend on each
--hold resource, which the runtime writes for it.
`

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, os.Getenv))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" || args[0] == "-help" {
		if _, err := io.WriteString(stdout, usage); err != nil {
			return 1
		}
		return 0
	}
	if args[0] == "serve" {
		return runServe(ctx, args[1:], stdout, stderr, getenv)
	}
	//unchecked: CLI output; the exit code reports the outcome
	fmt.Fprintf(stderr, "residencyd: unknown command %q\n\n%s", args[0], usage)
	return 2
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	//unchecked: usage text on a help or error path
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	endpoint := fs.String("endpoint", "residency", "")
	state := fs.String("state", "", "")
	var borrowers list
	fs.Var(&borrowers, "borrower-program", "")
	var holds, configs list
	fs.Var(&holds, "hold", "")
	resourceEndpoint := fs.String("resource-endpoint", "", "")
	modelStore := fs.String("model-store", modelplace.DefaultModelStore(getenv), "")
	fs.Var(&configs, "config", "")
	home := fs.String("home", "", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fail := func(code int, format string, a ...any) int {
		//unchecked: CLI output; the exit code reports the outcome
		fmt.Fprintf(stderr, "residencyd serve: "+format+"\n", a...)
		return code
	}
	if fs.NArg() != 0 {
		return fail(2, "unexpected arguments %q", fs.Args())
	}
	if *state == "" {
		return fail(2, "--state is required")
	}
	// The state folder is made, or made again, at every start (KIT-MR15).
	if err := os.MkdirAll(*state, 0o700); err != nil {
		return fail(1, "state folder: %v", err)
	}
	address, err := serveEndpoint(*endpoint)
	if err != nil {
		return fail(2, "%v", err)
	}
	programs, err := borrowerPrograms(borrowers)
	if err != nil {
		return fail(2, "%v", err)
	}
	authorize, err := residency.EngineProviders(programs...)
	if err != nil {
		return fail(2, "%v", err)
	}
	memory, card, err := readHolds(holds)
	if err != nil {
		return fail(2, "%v", err)
	}
	if len(configs) == 0 {
		configs = list{getenv("INVENTORYD_CONFIG")}
	}
	cfg, err := loadConfigs(configs)
	if err != nil {
		return fail(2, "configuration: %v", err)
	}
	env := source.Env{GOOS: runtime.GOOS, Getenv: getenv, Config: cfg, Home: *home}
	if env.Home == "" {
		if env.Home, err = os.UserHomeDir(); err != nil {
			return fail(2, "no home directory; pass --home")
		}
	}
	// A folder model's digests are the ones inventoryd's on-demand hash
	// recorded (LS-13). The fill proves them, and a digest the file no
	// longer holds leaves the record, so the next listing hashes it again.
	env.Digests = source.NewDigestReader(env.DigestRecordPath())
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	rightsClient := borrowRightsClient(getenv)
	if rightsClient == nil {
		// Without the starting runtime's leaf and its Rights endpoint every
		// loan reads unavailable; the line names why.
		logger.Warn("no Rights client: residencyd was started without the runtime's leaf or Rights endpoint, and every loan reads unavailable")
	}
	// catalogue is OA's model catalogue, when residencyd was given the
	// model store; a disproved file is marked damaged in it.
	var catalogue *modelpack.Catalogue
	damage := bridge.RuntimeDamageReports(ctx, env, getenv, func(format string, a ...any) { logger.Warn(fmt.Sprintf(format, a...)) })
	options := residency.Options{Resolver: storesResolver{bridge.NewLocalStores(env)}, Authorize: residency.RequireBorrowRights(authorize, rightsClient),
		Logf: func(format string, a ...any) { logger.Info(fmt.Sprintf(format, a...)) },
		Disproved: func(model string, p residency.Part) {
			logger.Warn("a recorded digest failed its proof; the model is read from its file and the inventory hashes the file again", "model", model, "role", p.Role)
			damage(p.Extent.Path, strings.TrimPrefix(p.Digest, "sha256:"))
			markDamaged(catalogue, logger, model, p)
		},
		// A proof behind a load waits for mains power.
		OnBattery: modelpack.SystemPackConditions().OnBattery}
	// The span records live in the model store's spans folder, where the
	// store's owner reads each proof; in the state folder without a store.
	if options.Records, err = modelpack.OpenLenderRecords(ctx, *modelStore, *state, options.Logf); err != nil {
		logger.Warn("span records unavailable; every fill hashes its model whole", "error", err)
		options.Records = nil
	}
	leaseEndpoint := *resourceEndpoint
	if leaseEndpoint == "" {
		// The endpoint the starting runtime names (facade FAC-R8), else the
		// installed runtime's.
		leaseEndpoint = os.Getenv("ABSTRACTION_RESOURCE_ENDPOINT")
	}
	if leaseEndpoint == "" {
		leaseEndpoint, _ = bootstrap.InstalledEndpoint("resource-table-v1")
	}
	ready := func() (bool, string) { return true, "" }
	if memory || card != "" {
		// One lease per model per resource, each the holding of a lease
		// group its borrowers' leases join (KIT-MR14).
		// The starting runtime's own lease service is verified as that
		// runtime, so the holdings' revocation notices park (IPC-A5).
		var leaseServer *listen.ServerExpectation
		if leaseEndpoint == getenv("ABSTRACTION_RESOURCE_ENDPOINT") {
			leaseServer = providerhost.RuntimeServer(getenv)
		}
		transport := listen.FrameClient{Endpoint: leaseEndpoint, Server: leaseServer}
		leases := res.NewLeasesClient(transport)
		options.Hold = residency.ResourceHolds(leases, 10*time.Second)
		options.Groups = leases
		ready = answering(res.NewTableClient(transport))
	}
	if memory {
		options.Memory = holdMemory
	} else {
		logger.Info("no --hold memory: model memory is counted in no abstraction.resource holding")
	}
	if card != "" {
		// A GGUF model's weights are held in the card's device memory
		// (KIT-MR9); every other model is lent from memory.
		options.Card, options.OpenDevice, options.TensorStarts = card, openCard(card), tensorStarts
	} else {
		logger.Info("no --hold card:N: every model is lent from memory")
	}
	if *modelStore != "" {
		if l, err := modelpack.OpenLoader(*modelStore, modelpack.LoaderOptions{Context: ctx, Name: "residency", Profile: "residency",
			Missing: errors.New("no NPU decoding kit is installed"),
			Logf:    func(format string, a ...any) { logger.Info(fmt.Sprintf(format, a...)) }}); err == nil {
			options.Packages, catalogue = l, l.Catalogue()
		} else {
			logger.Info("model packages: every part fills from where it is held", "error", err)
		}
	}
	lender := residency.New(options)
	defer lender.Close()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	if card != "" {
		// A GPU reset re-checks every device holding before its next loan
		// (KIT-MR11; resource RES-G2). Without the platform's records a
		// lost device still gives its holdings up at their next copy.
		guard, err := gpufault.ForProvider(gpufault.ProviderOptions{Name: "residencyd", Logger: logger,
			Report: func(err error) { logger.Warn("gpu fault handling", "error", err) }})
		if err != nil {
			logger.Warn("GPU resets are not watched; a lost device is found at its next copy", "error", err)
		} else {
			guard.Attach(resetSignal{lender})
			go guard.Run(ctx)
		}
	}
	host, err := residency.Listen(address, lender)
	if err != nil {
		return fail(1, "%v", err)
	}
	host.OnError = func(err error) { logger.Warn("call", "error", err) }
	host.Ready = ready
	//unchecked: CLI output; the exit code reports the outcome
	fmt.Fprintf(stdout, "residencyd serving abstraction.storage/loan@1 on %s\n", address)
	if err := host.Serve(ctx); err != nil {
		return fail(1, "%v", err)
	}
	return 0
}

func borrowRightsClient(getenv func(string) string) *rightsclient.Client {
	server := providerhost.RuntimeServer(getenv)
	if server == nil {
		return nil
	}
	endpoint := getenv(rightsclient.EndpointVariable)
	if endpoint == "" {
		endpoint, _ = bootstrap.InstalledEndpoint("rights-authorization-v1")
	}
	if endpoint == "" {
		return nil
	}
	return rightsclient.NewWithTransport(listen.FrameClient{Endpoint: endpoint, Server: server})
}

// holdMemory is the abstraction.resource resource section parts are counted
// in (KIT-MR2).
const holdMemory = "memory"

// holdCard is one card:N hold, the adapter device parts are allocated on.
var holdCard = regexp.MustCompile(`^card:(0|[1-9][0-9]{0,3})$`)

// readHolds reads the repeated --hold values: at most one memory and at
// most one card:N (KIT-MR15).
func readHolds(holds []string) (memory bool, card string, err error) {
	for _, h := range holds {
		switch {
		case h == holdMemory:
			if memory {
				return false, "", errors.New("--hold memory is named twice")
			}
			memory = true
		case holdCard.MatchString(h):
			if card != "" {
				return false, "", fmt.Errorf("--hold names two cards, %s and %s", card, h)
			}
			card = h
		default:
			return false, "", fmt.Errorf("--hold %q is neither memory nor card:N", h)
		}
	}
	return memory, card, nil
}

// loadConfigs reads each store configuration and joins every list of stores
// they hold, as modelhostd serve --config does (modelhost host.LoadConfigs).
// An empty path reads the configuration of no file.
func loadConfigs(paths []string) (source.Config, error) {
	var joined source.Config
	into := reflect.ValueOf(&joined).Elem()
	for _, path := range paths {
		c, err := source.LoadConfig(path)
		if err != nil {
			return source.Config{}, err
		}
		from := reflect.ValueOf(c)
		for i := 0; i < into.NumField(); i++ {
			if into.Field(i).Kind() != reflect.Slice {
				return source.Config{}, fmt.Errorf("store configuration field %s is not a list", into.Type().Field(i).Name)
			}
			into.Field(i).Set(reflect.AppendSlice(into.Field(i), from.Field(i)))
		}
	}
	return joined, nil
}

// answering is loan@1's readiness while memory is held: ready once the
// resource service answers, not_ready with its reason before. A reading is
// kept for two seconds, the supervisor's probe interval.
func answering(table *res.TableClient) func() (bool, string) {
	var mu sync.Mutex
	var at time.Time
	var why string
	return func() (bool, string) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(at) >= 2*time.Second {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			reply, err := table.WithContext(ctx).Resources()
			cancel()
			if err == nil && reply.Outcome != res.ResourceCallOutcomeOk {
				err = fmt.Errorf("Resources outcome %s", reply.Outcome)
			}
			at, why = time.Now(), ""
			if err != nil {
				why = "resource: " + err.Error()
			}
		}
		return why == "", why
	}
}

// storesResolver resolves a manifest id to its lent parts through the local
// stores' projection. A part with no published digest cannot be proved and
// is refused.
type storesResolver struct{ stores *bridge.LocalStores }

func (r storesResolver) Parts(_ context.Context, model string) ([]residency.Part, error) {
	entries, err := r.stores.Entries(model, source.LentRoles...)
	if errors.Is(err, bridge.ErrUnknownObject) {
		return nil, fmt.Errorf("%w: %v", residency.ErrUnknownModel, err)
	}
	if err != nil {
		return nil, err
	}
	parts := make([]residency.Part, 0, len(entries))
	for _, e := range entries {
		if e.Digest == "" {
			return nil, fmt.Errorf("residencyd: the %s part of %s has no published digest", e.Role, model)
		}
		extent, err := e.Binding.Extent()
		if err != nil {
			return nil, err
		}
		parts = append(parts, residency.Part{Role: e.Role, Digest: e.Digest, Length: e.Size, Extent: extent})
	}
	return parts, nil
}

// ManifestsWith names the manifests whose lent entries hold digest, for a
// loan of one stored object by its digest.
func (r storesResolver) ManifestsWith(_ context.Context, digest string) ([]string, error) {
	return r.stores.ManifestsWith(digest, source.LentRoles...), nil
}

// borrowerPrograms is configured when it names programs, else the engine
// providers installed beside residencyd. It is fixed by the installation,
// never by the process connecting.
func borrowerPrograms(configured []string) ([]string, error) {
	if len(configured) > 0 {
		return configured, nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var programs []string
	for _, name := range []string{"modelhostd", "pytorchd"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		p := filepath.Join(filepath.Dir(self), name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			programs = append(programs, p)
		}
	}
	if len(programs) == 0 {
		return nil, errors.New("no engine provider is installed beside residencyd; pass --borrower-program")
	}
	return programs, nil
}

func serveEndpoint(value string) (string, error) {
	windowsDrive := len(value) >= 3 && ((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
	if filepath.IsAbs(value) || strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\\`) || windowsDrive {
		return value, nil
	}
	address, err := bootstrap.Endpoint(value)
	if err != nil {
		return "", fmt.Errorf("resolve short endpoint (names use [a-z0-9-]+): %w", err)
	}
	return address, nil
}
