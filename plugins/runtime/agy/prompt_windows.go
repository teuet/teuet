package main

import "encoding/json"

const agyPromptFlag = "--input-format"

// Stream one prompt and close stdin. This keeps the prompt out of the
// 32,767-UTF-16-unit Windows command line.
func agyPrompt(args []string) ([]string, []byte) {
	prompt := args[len(args)-1]
	message := struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}{Event: "user"}
	message.Message.Content = prompt
	stdin, _ := json.Marshal(message)
	return append(args[:len(args)-2], agyPromptFlag, "stream-json"), append(stdin, '\n')
}
