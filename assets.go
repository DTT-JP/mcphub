// Package assets は仕様側の定義ファイルをバイナリに埋め込む。
package assets

import _ "embed"

//go:embed db/schema.sql
var Schema string

//go:embed config/settings.json
var Settings []byte
