package main

import (
	"strings"
	"testing"
)

func TestWriteTable(t *testing.T) {
	rows := [][]string{
		{"name", "n"},
		{"alpha", "1"},
		{"café", "2"},
		{"Москва", "3"},
		{"東京", "4"},
		{"cafe\u0301", "5"},
		{green("東京"), "6"},
		{"👩‍💻", "7"},
		{"", "8"},
	}
	want := "name    n  \n" +
		"alpha   1  \n" +
		"café    2  \n" +
		"Москва  3  \n" +
		"東京    4  \n" +
		"cafe\u0301    5  \n" +
		green("東京") + "    6  \n" +
		"👩‍💻      7  \n" +
		"        8  \n"

	var out strings.Builder
	writeTable(&out, rows)
	if got := out.String(); got != want {
		t.Errorf("table = %q, want %q", got, want)
	}
}
