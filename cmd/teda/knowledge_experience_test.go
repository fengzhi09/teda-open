package main

import (
	"os"
	"testing"
)

const experienceCLITest = "TEDA_TEST_EXPERIENCE_CLI"

func TestExperienceCLISubprocess(t *testing.T) {
	if os.Getenv(experienceCLITest) == "" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"teda"}, os.Args[i+1:]...)
			main()
			os.Exit(0)
		}
	}
	t.Fatal("missing command")
}
