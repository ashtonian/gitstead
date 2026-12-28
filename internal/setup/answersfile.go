package setup

import (
	"bytes"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// ReadAnswers reads the answers WriteAnswers wrote to path, or someone did by
// hand, and validates them.
func ReadAnswers(path string) (Answers, error) {
	var a Answers
	data, err := os.ReadFile(path)
	if err != nil {
		return a, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err = dec.Decode(&a)
	if err != nil {
		err = fmt.Errorf("reading answers %s: %w", path, err)
		return a, err
	}
	err = a.Validate()
	return a, err
}

// WriteAnswers saves a to path, to repeat this setup elsewhere.
func WriteAnswers(path string, a Answers) error {
	data, err := yaml.Marshal(a)
	if err != nil {
		return err
	}
	err = os.WriteFile(path, data, 0o600)
	return err
}
