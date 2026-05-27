/*
 * Copyright (C) 2025. Gardel <gardel741@outlook.com> and contributors
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package util

import (
	"testing"
)

func TestParseOfficialTokenNoDot(t *testing.T) {
	_, _, err := ParseOfficialToken("noDot")
	if err == nil {
		t.Fatalf("ParseOfficialToken(\"noDot\") expected error, got nil")
	}
}

func TestParseOfficialTokenSingleDot(t *testing.T) {
	// Must not panic; should return an error.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ParseOfficialToken(\"abc.def\") panicked: %v", r)
		}
	}()
	_, _, err := ParseOfficialToken("abc.def")
	if err == nil {
		t.Fatalf("ParseOfficialToken(\"abc.def\") expected error, got nil")
	}
}

func TestParseOfficialTokenEmpty(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ParseOfficialToken(\"\") panicked: %v", r)
		}
	}()
	_, _, err := ParseOfficialToken("")
	if err == nil {
		t.Fatalf("ParseOfficialToken(\"\") expected error, got nil")
	}
}
