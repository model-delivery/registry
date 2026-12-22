// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
)

// ErrNotRegistry is a success whose answer is not a registry's, as from
// another web server at the address.
var ErrNotRegistry = errors.New("the answer is not a registry's")

// maxSmallDocument bounds an answer that is a line or two of JSON.
const maxSmallDocument = 64 << 10

// Health is the registry's answer to the health check.
type Health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// Health asks for the health check, which needs no token.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	err := c.small(ctx, "/healthz", &h)
	return h, err
}

// Identity is the token a request was made with, as the registry knows it.
type Identity struct {
	Name string
	Role string
}

// Whoami says which token the client presents. The registry answers 401
// for a token it does not know, and for none.
func (c *Client) Whoami(ctx context.Context) (Identity, error) {
	var doc struct {
		Name string `json:"name"`
		Auth struct {
			AccessToken struct {
				Role string `json:"role"`
			} `json:"accessToken"`
		} `json:"auth"`
	}
	if err := c.small(ctx, "/api/whoami-v2", &doc); err != nil {
		return Identity{}, err
	}
	if doc.Name == "" {
		return Identity{}, ErrNotRegistry
	}
	return Identity{Name: doc.Name, Role: doc.Auth.AccessToken.Role}, nil
}

func (c *Client) small(ctx context.Context, path string, v any) error {
	resp, err := c.do(ctx, get(path))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if json.NewDecoder(io.LimitReader(resp.Body, maxSmallDocument)).Decode(v) != nil {
		return ErrNotRegistry
	}
	return nil
}
