package drive

import (
	"context"

	"github.com/alcionai/clues"

	"github.com/sudoalex-zombie/corso/src/internal/data"
	bupMD "github.com/sudoalex-zombie/corso/src/pkg/backup/metadata"
	"github.com/sudoalex-zombie/corso/src/pkg/count"
	"github.com/sudoalex-zombie/corso/src/pkg/fault"
	"github.com/sudoalex-zombie/corso/src/pkg/store"
)

func DeserializeMetadataFiles(
	ctx context.Context,
	colls []data.RestoreCollection,
	counter *count.Bus,
) ([]store.MetadataFile, error) {
	deltas, prevs, _, err := deserializeAndValidateMetadata(ctx, colls, counter, fault.New(true))

	files := []store.MetadataFile{
		{
			Name: bupMD.PreviousPathFileName,
			Data: prevs,
		},
		{
			Name: bupMD.DeltaURLsFileName,
			Data: deltas,
		},
	}

	return files, clues.Stack(err).OrNil()
}
