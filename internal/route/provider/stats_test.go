package provider

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderStatisticsDuringReload(t *testing.T) {
	p, root, _, file := fileReloadFixture(t, unchangedRoutesYAML)
	require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0o600))

	done := make(chan struct{})
	go func() {
		defer close(done)
		reloadFile(p, root)
	}()
	stats := p.Statistics()
	<-done
	require.Equal(t, stats.Total, stats.RPs.Total)
	require.Zero(t, p.Statistics().Total)
}
