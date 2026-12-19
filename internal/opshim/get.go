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
	"fmt"
	"io"
	"slices"

	"git.rgst.io/jaredallard/asbx/internal/onepassword"
	"github.com/dustin/go-humanize"
)

// GetItemFunc gets the item titled, or with the ID, item, with only
// the fields the container may read, only from the vault with the name
// or ID vault, if it's set.
type GetItemFunc func(ctx context.Context, item, vault string) (*onepassword.FullItem, error)

// GetOptions are the options to [GetItem].
type GetOptions struct {
	// Vault, when set, only gets the item from the vault with this
	// name or ID.
	Vault string

	// Format is how the item is written, human (the default) or json,
	// as op item get writes it.
	Format string
}

// fieldName returns the name field is shown by, its label, or ID if it
// has none, after its section's.
func fieldName(field *onepassword.ItemField) string {
	name := field.Label
	if name == "" {
		name = field.ID
	}

	if field.Section == nil {
		return name
	}

	section := field.Section.Label
	if section == "" {
		section = field.Section.ID
	}

	return section + "." + name
}

// plainTypes are the types of the fields whose values aren't secret,
// so they're written without --format json.
var plainTypes = []string{"STRING", "EMAIL", "URL", "PHONE", "DATE", "MONTH_YEAR", "MENU"}

// writeItem writes item as op item get does. Since --reveal isn't
// supported, secret values, those of any field that isn't one of
// plainTypes, such as a password, SSH key or one-time password's seed,
// are left out, as op does without it, and op read is suggested
// instead.
func writeItem(w io.Writer, item *onepassword.FullItem) error {
	tw := newTable(w)
	fmt.Fprintf(tw, "ID:\t%s\n", item.ID)
	fmt.Fprintf(tw, "Title:\t%s\n", item.Title)
	fmt.Fprintf(tw, "Vault:\t%s (%s)\n", item.Vault.Name, item.Vault.ID)
	if !item.CreatedAt.IsZero() {
		fmt.Fprintf(tw, "Created:\t%s\n", humanize.Time(item.CreatedAt))
	}
	if !item.UpdatedAt.IsZero() {
		fmt.Fprintf(tw, "Updated:\t%s\n", humanize.Time(item.UpdatedAt))
	}
	if item.Version != 0 {
		fmt.Fprintf(tw, "Version:\t%d\n", item.Version)
	}
	if item.Category != "" {
		fmt.Fprintf(tw, "Category:\t%s\n", item.Category)
	}

	if len(item.Fields) > 0 {
		fmt.Fprintln(tw, "Fields:")
	}

	for i := range item.Fields {
		field := &item.Fields[i]
		value := field.Value
		if !slices.Contains(plainTypes, field.Type) {
			value = fmt.Sprintf("[use 'op read %s' to reveal]", field.Reference)
		}

		fmt.Fprintf(tw, "  %s:\t%s\n", fieldName(field), value)
	}

	return tw.Flush()
}

// GetItem writes the item get gets to w, as op item get does.
func GetItem(ctx context.Context, get GetItemFunc, w io.Writer, item string, opts GetOptions) error {
	if err := checkFormat(opts.Format); err != nil {
		return err
	}

	got, err := get(ctx, item, opts.Vault)
	if err != nil {
		return err
	}

	if opts.Format == "json" {
		return writeJSON(w, got)
	}

	return writeItem(w, got)
}
