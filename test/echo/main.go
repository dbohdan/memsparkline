package main

import (
	"fmt"
	"os"
)

// echo prints its arguments, one per line.
// It is used by the tests to verify that arguments pass through unchanged.
func main() {
	for _, arg := range os.Args[1:] {
		fmt.Println(arg)
	}
}
