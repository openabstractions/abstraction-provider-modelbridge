package bridge

import (
	"context"
	"errors"
	"fmt"

	"github.com/openabstractions/abstraction-facade/go-core/bootstrap"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-provider-kit/go/providerhost"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// RuntimeDamageReports is source.DamageReports to the runtime's inventory@1
// at $ABSTRACTION_CONTENT_ENDPOINT, or the installed storage endpoint, held
// to the runtime's own server identity.
func RuntimeDamageReports(ctx context.Context, env source.Env, getenv func(string) string, logf func(string, ...any)) func(path, digest string) {
	return source.DamageReports(ctx, env, runtimeInventory(getenv), logf)
}

// RuntimeStoreLocator answers a store's folder as the runtime's inventory@1
// lists it: the locator, whether the folder is there, and an error when the
// inventory cannot be read. A store the inventory does not list answers an
// empty locator.
func RuntimeStoreLocator(ctx context.Context, getenv func(string) string) func(store string) (string, bool, error) {
	inventory := runtimeInventory(getenv)
	return func(store string) (string, bool, error) {
		client, err := inventory()
		if err != nil {
			return "", false, err
		}
		page, err := client.WithContext(ctx).ListStore(store, "", 1)
		if err != nil {
			return "", false, err
		}
		for _, s := range page.Stores {
			if s.Name == store {
				return s.Locator, s.Present, nil
			}
		}
		return "", false, nil
	}
}

// RuntimeStorePage answers every page of one store as the runtime's
// inventory@1 lists it, joined into one page.
func RuntimeStorePage(ctx context.Context, getenv func(string) string) func(store string) (content.SourcePage, error) {
	inventory := runtimeInventory(getenv)
	return func(store string) (content.SourcePage, error) {
		client, err := inventory()
		if err != nil {
			return content.SourcePage{}, err
		}
		var out content.SourcePage
		for page, err := range client.WithContext(ctx).ListStorePages(store, 256) {
			var restart *content.ListRestart
			switch {
			case errors.As(err, &restart):
				out = content.SourcePage{}
				continue
			case err != nil:
				return content.SourcePage{}, fmt.Errorf("the inventory did not list the store %s: %w", store, err)
			}
			out.Stores = append(out.Stores, page.Stores...)
			out.Manifests = append(out.Manifests, page.Manifests...)
			out.Objects = append(out.Objects, page.Objects...)
		}
		out.Complete = true
		return out, nil
	}
}

// runtimeInventory opens the runtime's inventory@1 at
// $ABSTRACTION_CONTENT_ENDPOINT, or the installed storage endpoint, held to
// the runtime's own server identity.
func runtimeInventory(getenv func(string) string) func() (*content.InventoryClient, error) {
	return func() (*content.InventoryClient, error) {
		endpoint := getenv("ABSTRACTION_CONTENT_ENDPOINT")
		if endpoint == "" {
			var err error
			if endpoint, err = bootstrap.InstalledEndpoint("storage-content-v1"); err != nil {
				return nil, err
			}
		}
		return content.NewInventoryClient(listen.FrameClient{Endpoint: endpoint, Server: providerhost.RuntimeServer(getenv)}), nil
	}
}
