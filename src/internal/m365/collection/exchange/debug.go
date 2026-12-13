package exchange

import (
	"context"

	"github.com/alcionai/clues"

	"github.com/sudoalex-zombie/corso/src/internal/data"
	"github.com/sudoalex-zombie/corso/src/pkg/store"
)

func DeserializeMetadataFiles(
	ctx context.Context,
	colls []data.RestoreCollection,
) ([]store.MetadataFile, error) {
	return nil, clues.New("TODO: needs implementation")
}
