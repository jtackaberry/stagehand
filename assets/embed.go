package assets

import (
	"embed"
)

//go:embed js/* css/*
var FS embed.FS

func GetBytes(name string) []byte {
	data, _ := FS.ReadFile(name)
	return data
}

func GetString(name string) string {
	return string(GetBytes(name))
}
