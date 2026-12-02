BINARY := bin/agent-sidecar
MACOS_APP := bin/AgentSessions.app
PLUGIN_LINK := $(HOME)/.gemini/config/plugins/agent-sidecar
ABS_BIN := $(CURDIR)/$(BINARY)
ABS_CFG := $(CURDIR)/config.yaml

.PHONY: build build-app open-app test probe tui demo-tui serve render-plugin install-plugin uninstall-plugin clean

build:
	@mkdir -p bin
	go build -o $(BINARY) ./cmd/agent-sidecar

render-plugin:
	@sed -e 's|{{AGENT_SIDECAR_BIN}}|$(ABS_BIN)|g' plugin/hooks.template.json > plugin/hooks.json
	@sed -e 's|{{AGENT_SIDECAR_BIN}}|$(ABS_BIN)|g' -e 's|{{AGENT_SIDECAR_CONFIG}}|$(ABS_CFG)|g' plugin/sidecars/bridge/sidecar.template.json > plugin/sidecars/bridge/sidecar.json
	@echo "Rendered plugin/hooks.json and plugin/sidecars/bridge/sidecar.json for $(CURDIR)"

build-app:
	@mkdir -p $(MACOS_APP)/Contents/MacOS
	cp macos/Info.plist $(MACOS_APP)/Contents/Info.plist
	swiftc -O -framework Cocoa -framework WebKit macos/AgentSessions.swift -o $(MACOS_APP)/Contents/MacOS/AgentSessions

open-app: build-app
	open $(MACOS_APP)

test:
	go test -v ./...

probe: build
	./$(BINARY) probe

tui: build
	./$(BINARY) tui

demo-tui: build
	./$(BINARY) tui --demo

serve: build
	./$(BINARY) serve

install-plugin: build render-plugin
	@mkdir -p $(HOME)/.gemini/config/plugins
	@if [ -L "$(PLUGIN_LINK)" ] || [ -e "$(PLUGIN_LINK)" ]; then \
		echo "Already exists: $(PLUGIN_LINK)"; \
	else \
		ln -s "$(CURDIR)/plugin" "$(PLUGIN_LINK)"; \
		echo "Linked $(PLUGIN_LINK) -> $(CURDIR)/plugin"; \
	fi
	@echo "Next: open Antigravity Customizations to verify/enable 'agent-sidecar'."

uninstall-plugin:
	@if [ -L "$(PLUGIN_LINK)" ]; then \
		rm "$(PLUGIN_LINK)"; \
		echo "Removed symlink $(PLUGIN_LINK)"; \
	else \
		echo "No symlink found at $(PLUGIN_LINK)"; \
	fi

clean:
	rm -rf bin
