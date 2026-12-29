package secret

// Default reads the operator password at use time through the environment provider.
func Default() *Environment {
	s, _ := NewEnvironment(Config{Environment: "GOCHAINKIT_KEYSTORE_PASSWORD"}, struct{}{})
	return s
}
