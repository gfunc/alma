//go:build !unix

package sandbox

func dirWritableByUser(dir string) bool {
	return false
}
