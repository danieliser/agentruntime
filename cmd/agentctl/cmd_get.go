package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

func cmdGet(ctx *Context, args []string) error {
	usage := fmt.Errorf("%w: get ID PATH [-o DEST]", ErrUsage)
	if len(args) != 2 && len(args) != 4 {
		return usage
	}
	var destination string
	if len(args) == 4 {
		if args[2] != "-o" || args[3] == "" {
			return usage
		}
		destination = args[3]
	}
	if args[0] == "" || args[1] == "" {
		return usage
	}
	body, err := ctx.API.client.OpenSessionFile(context.Background(), args[0], args[1])
	if err != nil {
		return ctx.API.safeError(err)
	}
	defer body.Close()
	if destination == "" || destination == "-" {
		_, err := io.Copy(ctx.Out, body)
		return err
	}
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, body)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return errors.Join(err, os.Remove(destination))
	}
	return nil
}
