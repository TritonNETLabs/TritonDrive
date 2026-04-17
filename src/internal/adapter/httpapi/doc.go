// Package httpapi serves the JSON and file-transfer API used by the web
// application and by machine clients holding API keys.
//
// Unlike the other adapters this one is ours to define, so it should expose
// the full VFS surface -- list, stat, read, write, delete -- under scoped API
// keys, rather than the upload-only endpoint the previous system offered.
package httpapi
