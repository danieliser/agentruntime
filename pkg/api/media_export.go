package api

import (
	"context"
	"errors"
	"io"

	"github.com/danieliser/agentruntime/pkg/mediaredact"
)

// redactingTarExporter wraps a provider-state tar exporter so the archive
// AgentD stores holds provider-valid placeholders instead of media, and no
// media files. The provider state inside Docker is not changed.
func redactingTarExporter(exporter func(context.Context, io.Writer) error) func(context.Context, io.Writer) error {
	return func(ctx context.Context, writer io.Writer) error {
		reader, pipe := io.Pipe()
		exported := make(chan error, 1)
		go func() {
			err := exporter(ctx, pipe)
			_ = pipe.CloseWithError(err)
			exported <- err
		}()
		_, filterErr := mediaredact.FilterTar(writer, reader, mediaredact.ModeTranscript)
		if filterErr == nil {
			// Drain end-of-archive padding so the exporter finishes cleanly.
			_, filterErr = io.Copy(io.Discard, reader)
		}
		_ = reader.CloseWithError(errors.New("provider state filter stopped"))
		return errors.Join(<-exported, filterErr)
	}
}
