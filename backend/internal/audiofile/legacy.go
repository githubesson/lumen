package audiofile

import (
	"context"
	"fmt"
	"os"

	"github.com/githubesson/lumen/internal/thirdparty/tag"
)

// LegacySum reads the old checksum for a recording already identified with
// tag.Sum. It may cover only a prefix, so it cannot establish a match alone.
func LegacySum(ctx context.Context, path string) (sum string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("legacy audio checksum: %v", p)
		}
	}()
	return tag.Sum(&hashReadSeeker{ctx: ctx, ReadSeeker: f})
}
