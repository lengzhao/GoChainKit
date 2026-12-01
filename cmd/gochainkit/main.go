package main

import (
	_ "github.com/lengzhao/GoChainKit/plugins/all"
	"github.com/lengzhao/GoChainKit/plugins/startup"
	"github.com/lengzhao/pluginkit/app"
)

func main() { app.Main(startup.Profile()) }
