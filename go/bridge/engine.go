package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/openabstractions/abstraction-facade/go-core/redact"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/adapters/lmstudio"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/snapshot"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
)

// LendDirectory is the one directory this provider creates inside an engine's
// own models directory. LM Studio reads the top level as the publisher, so
// every borrowed model is visibly borrowed in that engine's own list.
const LendDirectory = "openabstractions-lend"

// Engine is an installed engine a file can be lent to.
type Engine interface {
	// Name is the declared host name a lend names.
	Name() string
	// Root is the directory every lend of o to this engine sits under. LM
	// Studio and Lemonade answer the same directory for every object; a
	// FolderLayout answers one directory per o's classified kind. A refusal here
	// is unsupported_engine.
	Root(o Object) (string, error)
	// Accept points the engine at root, for an engine that has to be told,
	// within ctx, the lend call's context. It runs on every lend, because the
	// setting is the engine's, not this provider's, and a person or a restart
	// can change it back.
	Accept(ctx context.Context, root string) error
}

// LMStudio lends into LM Studio's own models folder, where it borrows the
// publisher/model/file layout that folder already is. LM Studio reads new
// subdirectories without being told; the 2026-09-22 experiment measured it
// listing a linked GGUF within 30 seconds with no restart. Every servable
// GGUF answers under the one root, regardless of kind.
type LMStudio struct{ Env source.Env }

func (LMStudio) Name() string { return "lmstudio" }

func (e LMStudio) Root(Object) (string, error) {
	d := lmstudio.Adapter{}.Discover(e.Env)
	for _, s := range d.Stores {
		if s.Name == "lmstudio" {
			if !s.Present {
				return "", fmt.Errorf("LM Studio's models folder %s does not exist", s.Locator)
			}
			return filepath.Join(s.Locator, LendDirectory), nil
		}
	}
	return "", errors.New("LM Studio has no models folder on this machine")
}

func (LMStudio) Accept(context.Context, string) error { return nil }

// Lemonade lends into one directory this provider owns and tells Lemonade to
// scan it. Lemonade's own documentation names extra_models_dir as a setting
// changeable at runtime through POST /internal/set, so no person edits
// config.json for a lend; a Lemonade that will not take the setting is
// unsupported_engine.
type Lemonade struct {
	// Directory is the OA-managed directory of links, outside any store.
	Directory string
	// Base is where Lemonade answers, such as http://localhost:8000.
	Base string
	// Client is the HTTP client; nil uses http.DefaultClient. The lend call's
	// context bounds each request.
	Client *http.Client
}

func (Lemonade) Name() string { return "lemonade" }

func (e Lemonade) Root(Object) (string, error) {
	if e.Directory == "" {
		return "", errors.New("no lent-models directory is configured for Lemonade")
	}
	if e.Base == "" {
		return "", errors.New("no Lemonade server address is configured; extra_models_dir cannot be set without a person editing config.json")
	}
	return e.Directory, nil
}

// Accept writes extra_models_dir through Lemonade's own settings endpoint. A
// server that is not answering, or one that refuses the setting, leaves the
// lend refused: this provider never edits another program's configuration file.
func (e Lemonade) Accept(ctx context.Context, root string) error {
	body, err := json.Marshal(map[string]string{"extra_models_dir": filepath.ToSlash(root)})
	if err != nil {
		return err
	}
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Base+"/internal/set", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("Lemonade at %s did not answer: %w", e.Base, err)
	}
	defer response.Body.Close()
	//unchecked: detail is best-effort diagnostic text for the error message below; a partial read on failure still shows useful content
	detail, _ := io.ReadAll(io.LimitReader(response.Body, 512))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// Lemonade's reply reaches the lend's detail only as redact.Line
		// makes it.
		return fmt.Errorf("Lemonade at %s refused extra_models_dir: %s %s", e.Base, response.Status, redact.Line(string(detail), 0))
	}
	return nil
}

// FolderLayout is an engine whose models folder keeps one folder per kind,
// declared as data by the engine's own integration: the store whose root is
// the models folder, and the folder below it for each kind. A kind outside
// Folders carries no target folder: the lend is unsupported_engine, the
// contract's own outcome for an engine a file cannot be placed with. A lend
// sits in LendDirectory inside the kind's folder, which the engine picks up
// on its own next listing; this provider edits no file of the engine's.
type FolderLayout struct {
	// Engine is the declared host name a lend names.
	Engine string `json:"engine"`
	// Store is the name of the local store whose root is the engine's models
	// folder. Its own objects, and those of its numbered copies
	// ("<store>#2" and onward), carry their kind as the leading folder of
	// their names.
	Store string `json:"store"`
	// Folders maps each kind to its folder below the models folder.
	Folders map[string]string `json:"folders"`
	// Env is the machine the store is discovered on.
	Env source.Env `json:"-"`
	// Adapters discover the store; nil reads every adapter.
	Adapters []source.Adapter `json:"-"`
	// Located answers the models folder of a store that no adapter of this
	// provider discovers: a store the engine's own package serves to the
	// runtime's inventory. Nil looks nowhere else.
	Located func(store string) (locator string, present bool, err error) `json:"-"`
}

func (e FolderLayout) Name() string { return e.Engine }

func (e FolderLayout) Root(o Object) (string, error) {
	if o.Kind == "" {
		return "", fmt.Errorf("%s carries no classified kind for %s; this provider will not guess one", o.File, e.Engine)
	}
	folder, known := e.Folders[o.Kind]
	if !known || !familyComponent(folder) {
		return "", fmt.Errorf("%s keeps no folder for kind %q", e.Engine, o.Kind)
	}
	adapters := e.Adapters
	if adapters == nil {
		adapters = snapshot.Adapters()
	}
	for _, a := range adapters {
		for _, s := range a.Discover(e.Env).Stores {
			if s.Name != e.Store {
				continue
			}
			if !s.Present {
				return "", fmt.Errorf("%s's models folder %s does not exist", e.Engine, s.Locator)
			}
			return filepath.Join(s.Locator, folder, LendDirectory), nil
		}
	}
	if e.Located != nil {
		locator, present, err := e.Located(e.Store)
		switch {
		case err != nil:
			return "", fmt.Errorf("%s's models folder could not be read from the inventory: %w", e.Engine, err)
		case locator != "" && !present:
			return "", fmt.Errorf("%s's models folder %s does not exist", e.Engine, locator)
		case locator != "":
			return filepath.Join(locator, folder, LendDirectory), nil
		}
	}
	return "", fmt.Errorf("%s has no models folder on this machine", e.Engine)
}

func (FolderLayout) Accept(context.Context, string) error { return nil }

// folderLayoutLimit bounds one layout file.
const folderLayoutLimit = 65536

// ReadFolderLayouts reads every *.json file in dir as one FolderLayout, in
// name order, each for env. A missing dir holds none. A file that cannot be
// read, or declares no engine, no store or a folder that is not one plain
// name, is left out with one line to warn.
func ReadFolderLayouts(dir string, env source.Env, warn func(format string, a ...any)) []FolderLayout {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			warn("modelbridge: the layouts folder %s could not be read: %v", dir, err)
		}
		return nil
	}
	var out []FolderLayout
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		layout, err := readFolderLayout(path)
		if err != nil {
			warn("modelbridge: the layout %s is left out: %v", path, err)
			continue
		}
		if slices.ContainsFunc(out, func(l FolderLayout) bool { return l.Engine == layout.Engine }) {
			warn("modelbridge: the layout %s is left out: engine %s is declared earlier", path, layout.Engine)
			continue
		}
		layout.Env = env
		out = append(out, layout)
	}
	return out
}

func readFolderLayout(path string) (FolderLayout, error) {
	f, err := os.Open(path)
	if err != nil {
		return FolderLayout{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, folderLayoutLimit+1))
	if err != nil {
		return FolderLayout{}, err
	}
	if len(raw) > folderLayoutLimit {
		return FolderLayout{}, errors.New("the file exceeds 64 KiB")
	}
	var layout FolderLayout
	if err := json.Unmarshal(raw, &layout); err != nil {
		return FolderLayout{}, err
	}
	if !familyComponent(layout.Engine) || layout.Store == "" || len(layout.Folders) == 0 {
		return FolderLayout{}, errors.New("it declares no engine, store or folders")
	}
	for kind, folder := range layout.Folders {
		if kind == "" || !familyComponent(folder) {
			return FolderLayout{}, fmt.Errorf("kind %q has no plain folder name", kind)
		}
	}
	return layout, nil
}
