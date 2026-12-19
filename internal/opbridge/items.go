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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"git.rgst.io/jaredallard/asbx/internal/onepassword"
)

// itemNames returns the names item and its vault can be referred to by
// in a ref: their names and their IDs. Names with a / or ? are left
// out, since they'd be taken as more than one segment of a ref, or as
// the start of its query string, and op uses the ID instead.
func itemNames(item *onepassword.Item) (vaults, items []string) {
	unusable := func(name string) bool { return strings.ContainsAny(name, "/?") }
	vaults = slices.DeleteFunc([]string{item.Vault.Name, item.Vault.ID}, unusable)
	items = slices.DeleteFunc([]string{item.Title, item.ID}, unusable)

	return vaults, items
}

// mayAllow reports whether allow could allow a field of item, however
// it and its vault are referred to.
func mayAllow(allow *Allowlist, item *onepassword.Item) bool {
	vaults, items := itemNames(item)
	for _, vault := range vaults {
		for _, name := range items {
			if allow.mayAllowItem(vault, name) {
				return true
			}
		}
	}

	return false
}

// refVariants returns ref, the ref op gives one of item's fields, as it
// would be written with each name item and its vault can be referred
// to by, without its query string. op uses names or IDs in refs, but an
// entry can use either.
func refVariants(item *onepassword.Item, ref string) []string {
	// op://vault/item/[section/]field[?query], of which only the field,
	// and its section, is kept.
	parts := strings.SplitN(strings.TrimPrefix(ref, refPrefix), "/", 3)
	if len(parts) != 3 {
		return nil
	}

	field, _, _ := strings.Cut(parts[2], "?")

	vaults, items := itemNames(item)
	variants := make([]string, 0, len(vaults)*len(items))
	for _, vault := range vaults {
		for _, name := range items {
			variants = append(variants, refPrefix+vault+"/"+name+"/"+field)
		}
	}

	return variants
}

// allowsAnyField reports whether allow allows one of refs, the refs of
// item's fields, or an attribute of one, however it and its vault are
// referred to.
func allowsAnyField(allow *Allowlist, item *onepassword.Item, refs []string) bool {
	for _, ref := range refs {
		if slices.ContainsFunc(refVariants(item, ref), allow.allowsField) {
			return true
		}
	}

	return false
}

// allowsValue reports whether allow allows the value of the field of
// item at ref, however it and its vault are referred to. Unlike
// [allowsAnyField], an entry that only allows an attribute of it, such
// as a one-time password's current code, doesn't allow its value.
func allowsValue(allow *Allowlist, item *onepassword.Item, ref string) bool {
	return slices.ContainsFunc(refVariants(item, ref), allow.Allows)
}

// refNamesField reports whether the ref op gives field ends with its
// label or ID, without its query string. A label with a / or ? in it
// would be taken as more than one segment of a ref, or as the start of
// its query string, so a ref that ends with anything else isn't
// trusted to refer to field.
func refNamesField(field *onepassword.ItemField) bool {
	rest, ok := strings.CutPrefix(field.Reference, refPrefix)
	if !ok {
		return false
	}

	name, _, _ := strings.Cut(rest[strings.LastIndex(rest, "/")+1:], "?")
	return name != "" && (name == field.Label || name == field.ID)
}

// inVault reports whether item is in the vault with the name or ID
// vault, which every item is if it's empty.
func inVault(item *onepassword.Item, vault string) bool {
	return vault == "" || item.Vault.Name == vault || item.Vault.ID == vault
}

// candidates returns the items that match and that allow could allow a
// field of.
func candidates(items []onepassword.Item, allow *Allowlist, match func(*onepassword.Item) bool) []onepassword.Item {
	var matched []onepassword.Item
	for i := range items {
		if match(&items[i]) && mayAllow(allow, &items[i]) {
			matched = append(matched, items[i])
		}
	}

	return matched
}

// withAllowedField returns the items that have a field allow allows,
// with op getting their fields, unless there are none.
func withAllowedField(ctx context.Context, op OP, allow *Allowlist, items []onepassword.Item) ([]onepassword.Item, error) {
	if len(items) == 0 {
		return nil, nil
	}

	refs, err := op.FieldRefs(ctx, items)
	if err != nil {
		return nil, err
	}

	var allowed []onepassword.Item
	for i := range items {
		if allowsAnyField(allow, &items[i], refs[items[i].ID]) {
			allowed = append(allowed, items[i])
		}
	}

	return allowed, nil
}

// allowedItems returns the items, listed with op, that match and have
// a field allow allows. Only the items that match and allow could allow
// are given to op to get their fields.
//
// Nothing match uses, such as a vault, is given to op, since op failing
// to find it would tell the container whether something it may not
// read exists.
func allowedItems(ctx context.Context, op OP, allow *Allowlist, match func(*onepassword.Item) bool) ([]onepassword.Item, error) {
	items, err := op.ListItems(ctx)
	if err != nil {
		return nil, err
	}

	return withAllowedField(ctx, op, allow, candidates(items, allow, match))
}

// allowedItem returns the item titled, or with the ID, item, only from
// the vault with the name or ID vault, if it's set, with only the
// fields whose values allow allows. It's only returned if
// [allowedItems] would list it, and the error is the same whether it
// doesn't exist or isn't allowed, so the container can't tell which.
//
// A field's value is only given if op read would read it: a ref more
// than one of the item's fields has is ambiguous to op read, so neither
// is given, nor is one whose ref doesn't end with its label or ID.
func allowedItem(ctx context.Context, op OP, allow *Allowlist, vault, item string) (*onepassword.FullItem, error) {
	listed, err := op.ListItems(ctx)
	if err != nil {
		return nil, err
	}

	notFound := fmt.Errorf("%q isn't an item you may read", item)
	items := candidates(listed, allow, func(i *onepassword.Item) bool {
		return inVault(i, vault) && (i.Title == item || i.ID == item)
	})

	// Only items that'd be listed make it ambiguous, so when more than
	// one could, op gets their fields to find out. When only one could,
	// the fields op gets with it are enough, which saves running op.
	if len(items) > 1 {
		if items, err = withAllowedField(ctx, op, allow, items); err != nil {
			return nil, err
		}
	}

	switch len(items) {
	case 0:
		return nil, notFound
	case 1:
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "more than one item matches %q, use its ID or --vault instead:", item)
		for i := range items {
			fmt.Fprintf(&b, "\n  %s, in vault %s (%s)", items[i].ID, items[i].Vault.Name, items[i].Vault.ID)
		}

		return nil, errors.New(b.String())
	}

	found := &items[0]
	got, err := op.GetItem(ctx, found.ID, found.Vault.ID)
	if err != nil {
		return nil, err
	}

	refs := make([]string, 0, len(got.Fields))
	fieldsWithRef := make(map[string]int, len(got.Fields))
	for i := range got.Fields {
		refs = append(refs, got.Fields[i].Reference)
		fieldsWithRef[got.Fields[i].Reference]++
	}

	if !allowsAnyField(allow, found, refs) {
		return nil, notFound
	}

	// The item is as it was listed, so nothing else about it is given
	// to the container, only its allowed fields and their sections.
	full := &onepassword.FullItem{Item: *found}
	for i := range got.Fields {
		field := &got.Fields[i]
		if fieldsWithRef[field.Reference] > 1 || !refNamesField(field) || !allowsValue(allow, found, field.Reference) {
			continue
		}

		full.Fields = append(full.Fields, *field)
		if field.Section != nil && !slices.Contains(full.Sections, *field.Section) {
			full.Sections = append(full.Sections, *field.Section)
		}
	}

	return full, nil
}
