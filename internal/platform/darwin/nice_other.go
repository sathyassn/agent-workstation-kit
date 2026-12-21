//go:build !darwin

package darwin

func processNice(int) (int, bool) { return 0, false }
