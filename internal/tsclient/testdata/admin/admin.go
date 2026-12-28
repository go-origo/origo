// Package admin has a type with the name of one in shapes.
package admin

// Thing is not shapes.Thing.
type Thing struct {
	Secret string `json:"secret"`
}
