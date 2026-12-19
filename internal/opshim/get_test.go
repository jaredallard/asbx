// Copyright (C) 2026 asbx contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.
//
// SPDX-License-Identifier: GPL-3.0

package opshim

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"git.rgst.io/jaredallard/asbx/internal/onepassword"
	"gotest.tools/v3/assert"
)

// testFullItem returns an item with a plain field, secret ones of each
// kind and one in a section.
func testFullItem() *onepassword.FullItem {
	api := onepassword.ItemSection{ID: "api-id", Label: "API"}
	return &onepassword.FullItem{
		Item: onepassword.Item{
			ID:       "abc123",
			Title:    "github",
			Version:  3,
			Vault:    onepassword.ItemVault{ID: "d", Name: "Dev"},
			Category: "LOGIN",
		},
		Sections: []onepassword.ItemSection{api},
		Fields: []onepassword.ItemField{
			{ID: "username", Label: "username", Type: "STRING", Value: "octocat", Reference: "op://Dev/github/username"},
			{ID: "password", Label: "password", Type: "CONCEALED", Value: "hunter2", Reference: "op://Dev/github/password"},
			{ID: "token", Section: &api, Label: "token", Type: "CONCEALED", Value: "ghp_x", Reference: "op://Dev/github/API/token"},
			{ID: "key", Label: "private key", Type: "SSHKEY", Value: "-----BEGIN", Reference: "op://Dev/github/private key"},
			{
				ID: "otp", Label: "one-time password", Type: "OTP", Value: "otpauth://totp/seed",
				Reference: "op://Dev/github/one-time password?attribute=otp",
			},
		},
	}
}

// getOf returns a [GetItemFunc] that gets item, whatever it's asked
// for.
func getOf(item *onepassword.FullItem) GetItemFunc {
	return func(context.Context, string, string) (*onepassword.FullItem, error) {
		return item, nil
	}
}

// TestGetItemHuman verifies that the item is written as op item get
// writes it, with secret values, such as an SSH key's or a one-time
// password's seed, left out, since --reveal isn't supported, and fields
// in sections named after them.
func TestGetItemHuman(t *testing.T) {
	item := testFullItem()
	item.UpdatedAt = time.Now().Add(-2 * time.Hour)

	var out strings.Builder
	assert.NilError(t, GetItem(t.Context(), getOf(item), &out, "github", GetOptions{}))
	assert.Equal(t, out.String(), ""+
		"ID:          abc123\n"+
		"Title:       github\n"+
		"Vault:       Dev (d)\n"+
		"Updated:     2 hours ago\n"+
		"Version:     3\n"+
		"Category:    LOGIN\n"+
		"Fields:\n"+
		"  username:             octocat\n"+
		"  password:             [use 'op read op://Dev/github/password' to reveal]\n"+
		"  API.token:            [use 'op read op://Dev/github/API/token' to reveal]\n"+
		"  private key:          [use 'op read op://Dev/github/private key' to reveal]\n"+
		"  one-time password:    [use 'op read op://Dev/github/one-time password?attribute=otp' to reveal]\n")
}

// TestGetItemJSON verifies that the item is written as JSON, as op item
// get --format json writes it, with its values.
func TestGetItemJSON(t *testing.T) {
	var out strings.Builder
	assert.NilError(t, GetItem(t.Context(), getOf(testFullItem()), &out, "github", GetOptions{Format: "json"}))

	var got onepassword.FullItem
	assert.NilError(t, json.Unmarshal([]byte(out.String()), &got), "GetItem() wrote invalid JSON: %s", out.String())
	assert.DeepEqual(t, &got, testFullItem())
}

// TestGetItemArgs verifies that the item and vault asked for are what's
// got, since the host does the looking up.
func TestGetItemArgs(t *testing.T) {
	var gotItem, gotVault string
	get := func(_ context.Context, item, vault string) (*onepassword.FullItem, error) {
		gotItem, gotVault = item, vault
		return testFullItem(), nil
	}

	var out strings.Builder
	assert.NilError(t, GetItem(t.Context(), get, &out, "github", GetOptions{Vault: "Dev"}))
	assert.Equal(t, gotItem, "github")
	assert.Equal(t, gotVault, "Dev")
}

// TestGetItemErrors verifies that an unknown format, or the item not
// being got, is an error.
func TestGetItemErrors(t *testing.T) {
	tests := []struct {
		name string
		get  GetItemFunc
		opts GetOptions
		want string
	}{
		{
			name: "UnknownFormat",
			get:  getOf(testFullItem()),
			opts: GetOptions{Format: "yaml"},
			want: `invalid --format "yaml"`,
		},
		{
			name: "GetFails",
			get: func(context.Context, string, string) (*onepassword.FullItem, error) {
				return nil, errors.New(`"github" isn't an item you may read`)
			},
			want: "isn't an item you may read",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			err := GetItem(t.Context(), tt.get, &out, "github", tt.opts)
			assert.ErrorContains(t, err, tt.want)
			assert.Equal(t, out.String(), "", "GetItem() wrote output despite failing")
		})
	}
}
