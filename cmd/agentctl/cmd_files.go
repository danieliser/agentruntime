package main

import (
	"context"
	"fmt"
	"strings"
)

func cmdFiles(ctx *Context, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return fmt.Errorf("%w: files ID", ErrUsage)
	}
	files, err := ctx.API.client.ListSessionFiles(context.Background(), args[0])
	if err != nil {
		return ctx.API.safeError(err)
	}
	var list strings.Builder
	for _, file := range files {
		fmt.Fprintf(&list, "%d\t%s\n", file.ByteLength, file.Path)
	}
	return WriteOutput(ctx.Out, ctx.Config, files, strings.TrimSuffix(list.String(), "\n"))
}
