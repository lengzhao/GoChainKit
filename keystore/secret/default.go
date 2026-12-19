package secret

// Default reads the operator password at use time through the environment provider.
func Default() *Environment { return &Environment{name: "GOCHAINKIT_KEYSTORE_PASSWORD"} }
