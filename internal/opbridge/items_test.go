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

package opbridge

import (
	"errors"
	"testing"

	"git.rgst.io/jaredallard/asbx/internal/onepassword"
	"gotest.tools/v3/assert"
)

// testItems returns an op with items in a few vaults, whose fields are
// at the refs op gives them.
func testItems() *fakeOP {
	dev := onepassword.ItemVault{ID: "dev-id", Name: "Dev"}
	return &fakeOP{
		items: []onepassword.Item{
			{ID: "github-id", Title: "github", Vault: dev},
			{ID: "aws-id", Title: "aws", Vault: dev},
			{ID: "totp-id", Title: "totp", Vault: dev},
			{ID: "bank-id", Title: "bank", Vault: onepassword.ItemVault{ID: "private-id", Name: "Private"}},
			{ID: "db-id", Title: "db", Vault: onepassword.ItemVault{ID: "agent-id", Name: "Agent"}},
			{ID: "slash-id", Title: "db/conn", Vault: onepassword.ItemVault{ID: "agent-id", Name: "Agent"}},
			{ID: "query-id", Title: "a?b", Vault: dev},
		},
		fields: map[string][]string{
			"github-id": {"op://Dev/github/token", "op://Dev/github/password"},
			"aws-id":    {"op://Dev/aws/access-key"},
			"totp-id":   {"op://Dev/totp/one-time password?attribute=otp"},
			"bank-id":   {"op://Private/bank/password"},
			"db-id":     {"op://Agent/db/conn/url"},
			"slash-id":  {"op://Agent/slash-id/url"},
			"query-id":  {"op://Dev/query-id/password"},
		},
	}
}

// vaultMatch returns a match for [allowedItems] of the items in vault,
// or every item if it's empty.
func vaultMatch(vault string) func(*onepassword.Item) bool {
	return func(item *onepassword.Item) bool { return inVault(item, vault) }
}

// TestAllowedItems verifies that only items with a field the allowlist
// allows are listed, however the entries refer to them, and only from
// the vault asked for, if any.
func TestAllowedItems(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		vault   string
		want    []string
	}{
		{name: "Field", entries: []string{"op://Dev/github/token"}, want: []string{"github-id"}},
		{name: "AnyItemWithField", entries: []string{"op://Dev/*/token"}, want: []string{"github-id"}},
		{name: "AnyFieldOfItem", entries: []string{"op://Dev/aws/*"}, want: []string{"aws-id"}},
		{name: "ByID", entries: []string{"op://private-id/bank-id/password"}, want: []string{"bank-id"}},
		{name: "Attribute", entries: []string{"op://Dev/totp/one-time password?attribute=otp"}, want: []string{"totp-id"}},
		{name: "SectionNotInStar", entries: []string{"op://Agent/db/*"}},
		{name: "SectionInDoubleStar", entries: []string{"op://Agent/db/**"}, want: []string{"db-id"}},
		{name: "SectionNotTitleWithSlash", entries: []string{"op://Agent/db/conn/url"}, want: []string{"db-id"}},
		{name: "QueryInTitleNotCut", entries: []string{"op://Dev/*", "op://Dev/*/token"}, want: []string{"github-id"}},
		{name: "QueryInTitleByID", entries: []string{"op://Dev/query-id/password"}, want: []string{"query-id"}},
		{
			name:    "Everything",
			entries: []string{"op://**"},
			want:    []string{"github-id", "aws-id", "totp-id", "bank-id", "db-id", "slash-id", "query-id"},
		},
		{name: "Nothing", entries: []string{"op://Other/**"}},
		{name: "VaultByName", entries: []string{"op://**"}, vault: "Private", want: []string{"bank-id"}},
		{name: "VaultByID", entries: []string{"op://**"}, vault: "agent-id", want: []string{"db-id", "slash-id"}},
		{name: "OtherVault", entries: []string{"op://**"}, vault: "Other"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allow, err := ParseAllowlist(tt.entries)
			assert.NilError(t, err)

			items, err := allowedItems(t.Context(), testItems(), allow, vaultMatch(tt.vault))
			assert.NilError(t, err)

			var got []string
			for _, item := range items {
				got = append(got, item.ID)
			}

			assert.DeepEqual(t, got, tt.want)
		})
	}
}

// TestAllowedItemsCandidates verifies that op is only asked for the
// fields of items an entry could allow, in the vault asked for, and not
// at all when there are none, so it doesn't fetch every item in the
// account.
func TestAllowedItemsCandidates(t *testing.T) {
	allow, err := ParseAllowlist([]string{"op://Dev/github/*"})
	assert.NilError(t, err)

	op := testItems()
	_, err = allowedItems(t.Context(), op, allow, vaultMatch(""))
	assert.NilError(t, err)
	assert.DeepEqual(t, op.got, [][]onepassword.Item{{op.items[0]}})

	allow, err = ParseAllowlist([]string{"op://**"})
	assert.NilError(t, err)

	op = testItems()
	_, err = allowedItems(t.Context(), op, allow, vaultMatch("Private"))
	assert.NilError(t, err)
	assert.DeepEqual(t, op.got, [][]onepassword.Item{{op.items[3]}})

	allow, err = ParseAllowlist([]string{"op://Other/**"})
	assert.NilError(t, err)

	op = testItems()
	_, err = allowedItems(t.Context(), op, allow, vaultMatch(""))
	assert.NilError(t, err)
	assert.Equal(t, len(op.got), 0, "FieldRefs() calls = %v, want none", op.got)
}

// TestAllowedItemsErrors verifies that op failing to list items, or to
// get their fields, is an error rather than no items.
func TestAllowedItemsErrors(t *testing.T) {
	allow, err := ParseAllowlist([]string{"op://**"})
	assert.NilError(t, err)

	tests := []struct {
		name string
		op   *fakeOP
	}{
		{name: "ListFails", op: &fakeOP{listErr: errors.New("not signed in")}},
		{name: "FieldsFail", op: &fakeOP{items: testItems().items, fieldsErr: errors.New("not signed in")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := allowedItems(t.Context(), tt.op, allow, vaultMatch(""))
			assert.ErrorContains(t, err, "not signed in", "allowedItems() = %v", got)
		})
	}
}

// fullItemsOP returns an op with full, whose fields are what it lists
// and gets.
func fullItemsOP(full ...*onepassword.FullItem) *fakeOP {
	op := &fakeOP{fields: map[string][]string{}, full: map[string]*onepassword.FullItem{}}
	for _, item := range full {
		op.items = append(op.items, item.Item)
		op.full[item.ID] = item
		for _, field := range item.Fields {
			op.fields[item.ID] = append(op.fields[item.ID], field.Reference)
		}
	}

	return op
}

// testFullItems returns an op with items with fields of each kind,
// including two with the same title in different vaults.
func testFullItems() *fakeOP {
	dev := onepassword.ItemVault{ID: "dev-id", Name: "Dev"}
	private := onepassword.ItemVault{ID: "private-id", Name: "Private"}
	agent := onepassword.ItemVault{ID: "agent-id", Name: "Agent"}
	conn := onepassword.ItemSection{ID: "conn-id", Label: "conn"}
	other := onepassword.ItemSection{ID: "other-id", Label: "other"}

	return fullItemsOP(
		&onepassword.FullItem{
			Item: onepassword.Item{ID: "gh-dev", Title: "github", Vault: dev},
			Fields: []onepassword.ItemField{
				{ID: "token", Label: "token", Type: "CONCEALED", Value: "ghp_x", Reference: "op://Dev/github/token"},
				{ID: "password", Label: "password", Type: "CONCEALED", Value: "hunter2", Reference: "op://Dev/github/password"},
				{ID: "username", Label: "username", Type: "STRING", Value: "octocat", Reference: "op://Dev/github/username"},
			},
		},
		&onepassword.FullItem{
			Item: onepassword.Item{ID: "gh-private", Title: "github", Vault: private},
			Fields: []onepassword.ItemField{
				{ID: "token", Label: "token", Type: "CONCEALED", Value: "ghp_y", Reference: "op://Private/github/token"},
			},
		},
		&onepassword.FullItem{
			Item: onepassword.Item{ID: "bank-id", Title: "bank", Vault: private},
			Fields: []onepassword.ItemField{
				{ID: "password", Label: "password", Type: "CONCEALED", Value: "money", Reference: "op://Private/bank/password"},
			},
		},
		&onepassword.FullItem{
			Item: onepassword.Item{ID: "totp-id", Title: "totp", Vault: dev},
			Fields: []onepassword.ItemField{
				{
					ID: "otp", Label: "one-time password", Type: "OTP", Value: "otpauth://totp/seed",
					Reference: "op://Dev/totp/one-time password?attribute=otp",
				},
			},
		},
		&onepassword.FullItem{
			Item:     onepassword.Item{ID: "db-id", Title: "db", Vault: agent},
			Sections: []onepassword.ItemSection{conn, other},
			Fields: []onepassword.ItemField{
				{ID: "url", Section: &conn, Label: "url", Type: "STRING", Value: "postgres://", Reference: "op://Agent/db/conn/url"},
				{ID: "notes", Label: "notes", Type: "STRING", Value: "hi", Reference: "op://Agent/db/notes"},
				{ID: "key", Section: &other, Label: "key", Type: "CONCEALED", Value: "k", Reference: "op://Agent/db/other/key"},
			},
		},
		&onepassword.FullItem{
			Item: onepassword.Item{ID: "dup-id", Title: "dup", Vault: dev},
			Fields: []onepassword.ItemField{
				{ID: "password", Label: "password", Type: "CONCEALED", Value: "builtin", Reference: "op://Dev/dup/password"},
				{ID: "custom", Label: "password", Type: "CONCEALED", Value: "custom", Reference: "op://Dev/dup/password"},
				{ID: "token", Label: "token", Type: "CONCEALED", Value: "t", Reference: "op://Dev/dup/token"},
			},
		},
		&onepassword.FullItem{
			Item: onepassword.Item{ID: "query-id", Title: "query", Vault: dev},
			Fields: []onepassword.ItemField{
				{ID: "a", Label: "a", Type: "CONCEALED", Value: "a", Reference: "op://Dev/query/a"},
				{ID: "ab", Label: "a?b", Type: "CONCEALED", Value: "a?b", Reference: "op://Dev/query/a?b"},
			},
		},
	)
}

// TestAllowedItem verifies that an item is only got if it'd be listed,
// by its title or ID and from the vault asked for, with only the fields
// whose values are allowed, and that it not existing or not being
// allowed are the same error. op only gets the fields of the items it
// could be first when more than one could, and only gets an item that
// could be allowed.
func TestAllowedItem(t *testing.T) {
	const notFound = `isn't an item you may read`

	tests := []struct {
		name     string
		entries  []string
		vault    string
		item     string
		want     string
		fields   []string
		sections []string
		err      string

		// fieldRefs is how many times op is asked for items' fields.
		fieldRefs int

		// gets are the items op gets when there's an error, which is
		// otherwise only want.
		gets []string
	}{
		{name: "ByTitle", entries: []string{"op://Dev/github/token"}, item: "github", want: "gh-dev", fields: []string{"token"}},
		{name: "ByID", entries: []string{"op://Dev/github/token"}, item: "gh-dev", want: "gh-dev", fields: []string{"token"}},
		{name: "VaultByName", entries: []string{"op://*/github/token"}, vault: "Dev", item: "github", want: "gh-dev", fields: []string{"token"}},
		{
			name: "VaultByID", entries: []string{"op://*/github/token"}, vault: "private-id", item: "github",
			want: "gh-private", fields: []string{"token"},
		},
		{
			name: "Ambiguous", entries: []string{"op://*/github/token"}, item: "github",
			err: `more than one item matches "github"`, fieldRefs: 1,
		},
		{
			name: "AmbiguousOnlyIfListed", entries: []string{"op://Dev/github/token", "op://Private/github/password"}, item: "github",
			want: "gh-dev", fields: []string{"token"}, fieldRefs: 1,
		},
		{name: "NoFieldAllowed", entries: []string{"op://Dev/github/nope"}, item: "github", err: notFound, gets: []string{"gh-dev"}},
		{name: "WrongVault", entries: []string{"op://Dev/github/token"}, vault: "Private", item: "github", err: notFound},
		{name: "MissingVault", entries: []string{"op://**"}, vault: "Nope", item: "github", err: notFound},
		{name: "Missing", entries: []string{"op://**"}, item: "nope", err: notFound},
		{name: "NotAllowed", entries: []string{"op://Dev/github/token"}, item: "bank", err: notFound},
		{
			name: "AnyField", entries: []string{"op://Dev/github/*"}, item: "github", want: "gh-dev",
			fields: []string{"token", "password", "username"},
		},
		{name: "EntryByID", entries: []string{"op://dev-id/gh-dev/password"}, item: "github", want: "gh-dev", fields: []string{"password"}},
		{
			name: "SectionInDoubleStar", entries: []string{"op://Agent/db/**"}, item: "db", want: "db-id",
			fields: []string{"url", "notes", "key"}, sections: []string{"conn-id", "other-id"},
		},
		{
			name: "OnlyUsedSections", entries: []string{"op://Agent/db/conn/url"}, item: "db", want: "db-id",
			fields: []string{"url"}, sections: []string{"conn-id"},
		},
		{name: "AttributeNotValue", entries: []string{"op://Dev/totp/one-time password?attribute=otp"}, item: "totp", want: "totp-id"},
		{name: "Value", entries: []string{"op://Dev/totp/one-time password"}, item: "totp", want: "totp-id", fields: []string{"otp"}},
		{name: "SharedRef", entries: []string{"op://Dev/dup/*"}, item: "dup", want: "dup-id", fields: []string{"token"}},
		{name: "QueryInLabel", entries: []string{"op://Dev/query/a"}, item: "query", want: "query-id", fields: []string{"a"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allow, err := ParseAllowlist(tt.entries)
			assert.NilError(t, err)

			op := testFullItems()
			got, err := allowedItem(t.Context(), op, allow, tt.vault, tt.item)
			assert.Equal(t, len(op.got), tt.fieldRefs, "FieldRefs() calls = %v", op.got)
			if tt.err != "" {
				assert.ErrorContains(t, err, tt.err, "allowedItem() = %v", got)
				assert.DeepEqual(t, op.gets, tt.gets)
				return
			}
			assert.NilError(t, err)
			assert.DeepEqual(t, op.gets, []string{tt.want})

			// The item is as it was listed.
			assert.DeepEqual(t, got.Item, op.full[tt.want].Item)

			var fields, sections []string
			for _, field := range got.Fields {
				fields = append(fields, field.ID)
			}
			for _, section := range got.Sections {
				sections = append(sections, section.ID)
			}

			assert.DeepEqual(t, fields, tt.fields)
			assert.DeepEqual(t, sections, tt.sections)
		})
	}
}

// TestAllowedItemErrors verifies that op failing to list items, get
// their fields or get the item is an error.
func TestAllowedItemErrors(t *testing.T) {
	allow, err := ParseAllowlist([]string{"op://**"})
	assert.NilError(t, err)

	tests := []struct {
		name string
		item string
		fail func(op *fakeOP)
	}{
		{name: "ListFails", item: "bank", fail: func(op *fakeOP) { op.listErr = errors.New("not signed in") }},
		{name: "FieldsFail", item: "github", fail: func(op *fakeOP) { op.fieldsErr = errors.New("not signed in") }},
		{name: "GetFails", item: "bank", fail: func(op *fakeOP) { op.getErr = errors.New("not signed in") }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := testFullItems()
			tt.fail(op)

			got, err := allowedItem(t.Context(), op, allow, "", tt.item)
			assert.ErrorContains(t, err, "not signed in", "allowedItem() = %v", got)
		})
	}
}
