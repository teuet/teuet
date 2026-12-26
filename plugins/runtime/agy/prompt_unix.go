//go:build unix

package main

const agyPromptFlag = "-p"

func agyPrompt(args []string) ([]string, []byte) { return args, nil }
