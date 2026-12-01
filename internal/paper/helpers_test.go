package paper

// Most tests feed BTCUSDT and ETHUSDT by name, so they pin the symbols instead of following DefaultSymbols.

func testDryRunConfig(dataDir string) DryRunConfig {
	cfg := DefaultDryRunConfig(dataDir)
	cfg.Symbols = []string{"BTCUSDT", "ETHUSDT"}
	return cfg
}

func testStreamConfig() StreamConfig {
	cfg := DefaultStreamConfig()
	cfg.Symbols = []string{"BTCUSDT", "ETHUSDT"}
	return cfg
}
