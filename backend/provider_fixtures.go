//go:build loomfixtures

package main

import (
	"context"
	"net/url"
	"os"
	"time"
)

const fixtureBuild = true

func (c *provider) pause(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u, err := url.Parse(c.fixtureBase)
	if err != nil {
		return err
	}
	u.Path = "/"
	u.RawPath = ""
	var out any
	return (endpoint{base: u.String()}).request(ctx, "pause-ocr", []any{os.Getpid(), "ocr"}, &out)
}
