import ApplicationServices
import Cocoa
import WebKit

final class AppDelegate: NSObject, NSApplicationDelegate, WKNavigationDelegate, WKScriptMessageHandler, NSWindowDelegate {
    private var window: NSWindow!
    private var webView: WKWebView!
    private var pinButton: NSButton!
    private var retryTimer: Timer?
    private let targetURL: URL
    private let pinDefaultsKey = "AgentSessionsFloatingPinned"

    override init() {
        let raw = ProcessInfo.processInfo.environment["AGENT_SIDECAR_URL"] ?? "http://127.0.0.1:47891/"
        self.targetURL = URL(string: raw) ?? URL(string: "http://127.0.0.1:47891/")!
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        setupMainMenu()
        setupWindow()
        loadTarget()
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag {
            window.makeKeyAndOrderFront(nil)
        }
        return true
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool {
        return true
    }

    private func setupWindow() {
        let screenFrame = NSScreen.main?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
        let defaultRect = NSRect(
            x: screenFrame.minX,
            y: screenFrame.minY,
            width: 330,
            height: screenFrame.height
        )

        let style: NSWindow.StyleMask = [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView]
        window = NSWindow(contentRect: defaultRect, styleMask: style, backing: .buffered, defer: false)
        window.title = "AGY Sessions"
        window.titleVisibility = .hidden
        window.titlebarAppearsTransparent = true
        window.isMovableByWindowBackground = false
        window.minSize = NSSize(width: 260, height: 420)
        window.delegate = self

        if !window.setFrameUsingName("AgentSessionsMainWindow") {
            window.setFrame(defaultRect, display: true)
        }
        window.setFrameAutosaveName("AgentSessionsMainWindow")

        let accessory = NSTitlebarAccessoryViewController()
        accessory.layoutAttribute = .trailing
        let barView = NSView(frame: NSRect(x: 0, y: 0, width: 92, height: 26))

        let dockBtn = makeTitlebarButton(symbol: "sidebar.left", tooltip: "贴靠屏幕最左侧", action: #selector(dockLeft))
        dockBtn.frame = NSRect(x: 2, y: 2, width: 26, height: 22)

        pinButton = makeTitlebarButton(symbol: "pin", tooltip: "窗口置顶开关", action: #selector(toggleFloating))
        pinButton.frame = NSRect(x: 32, y: 2, width: 26, height: 22)

        let reloadBtn = makeTitlebarButton(symbol: "arrow.clockwise", tooltip: "重新加载 (⌘R)", action: #selector(reloadPage))
        reloadBtn.frame = NSRect(x: 62, y: 2, width: 26, height: 22)

        barView.addSubview(dockBtn)
        barView.addSubview(pinButton)
        barView.addSubview(reloadBtn)
        accessory.view = barView
        window.addTitlebarAccessoryViewController(accessory)

        let floating = UserDefaults.standard.bool(forKey: pinDefaultsKey)
        applyFloating(floating)

        let container = NSView(frame: window.contentLayoutRect)
        container.autoresizingMask = [.width, .height]
        window.contentView = container

        let cfg = WKWebViewConfiguration()
        cfg.preferences.setValue(true, forKey: "developerExtrasEnabled")
        cfg.userContentController.add(self, name: "openConversation")

        webView = WKWebView(frame: .zero, configuration: cfg)
        webView.translatesAutoresizingMaskIntoConstraints = false
        webView.navigationDelegate = self
        webView.setValue(false, forKey: "drawsBackground")
        container.addSubview(webView)

        NSLayoutConstraint.activate([
            webView.topAnchor.constraint(equalTo: container.safeAreaLayoutGuide.topAnchor),
            webView.leadingAnchor.constraint(equalTo: container.leadingAnchor),
            webView.trailingAnchor.constraint(equalTo: container.trailingAnchor),
            webView.bottomAnchor.constraint(equalTo: container.bottomAnchor),
        ])

        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    // Native bridge invoked by index.html when a card is clicked inside AgentSessions.app.
    // Runs directly under AgentSessions.app's own TCC Accessibility identity instead of the background sidecar.
    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
        guard message.name == "openConversation",
              let dict = message.body as? [String: Any],
              let rawTitle = dict["title"] as? String else {
            return
        }
        let title = rawTitle.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !title.isEmpty else { return }
        openConversationInAntigravity(title: title)
    }

    private func openConversationInAntigravity(title: String) {
        let pb = NSPasteboard.general
        pb.clearContents()
        pb.setString(title, forType: .string)

        if !AXIsProcessTrusted() {
            // Prompt native macOS Accessibility dialog pointing directly at AgentSessions.app
            let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
            _ = AXIsProcessTrustedWithOptions(opts)
            activateAntigravity()
            sendToast("请在系统设置 → 辅助功能中勾选 AgentSessions（本次已复制标题，可先 ⌘K → ⌘V）")
            return
        }

        activateAntigravity()

        // Hardware key codes avoid Chinese IME interference:
        // ⌘K (40) -> ⌘A (0) -> ⌘V (9) -> Return (36)
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.14) {
            self.sendKey(keyCode: 40, flags: .maskCommand)
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.34) {
            self.sendKey(keyCode: 0, flags: .maskCommand)
            self.sendKey(keyCode: 9, flags: .maskCommand)
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.58) {
            self.sendKey(keyCode: 36, flags: [])
        }
    }

    private func activateAntigravity() {
        if let app = NSWorkspace.shared.runningApplications.first(where: {
            $0.localizedName == "Antigravity" || ($0.bundleURL?.lastPathComponent == "Antigravity.app")
        }) {
            app.activate(options: [.activateAllWindows])
            return
        }
        let appURL = URL(fileURLWithPath: "/Applications/Antigravity.app")
        NSWorkspace.shared.openApplication(at: appURL, configuration: NSWorkspace.OpenConfiguration())
    }

    private func sendKey(keyCode: CGKeyCode, flags: CGEventFlags) {
        guard let source = CGEventSource(stateID: .hidSystemState),
              let down = CGEvent(keyboardEventSource: source, virtualKey: keyCode, keyDown: true),
              let up = CGEvent(keyboardEventSource: source, virtualKey: keyCode, keyDown: false) else {
            return
        }
        down.flags = flags
        up.flags = flags
        down.post(tap: .cghidEventTap)
        up.post(tap: .cghidEventTap)
    }

    private func sendToast(_ msg: String) {
        guard let data = try? JSONSerialization.data(withJSONObject: [msg]),
              let json = String(data: data, encoding: .utf8) else {
            return
        }
        let js = "if (window.__agyToast) window.__agyToast((\(json))[0]);"
        DispatchQueue.main.async {
            self.webView.evaluateJavaScript(js, completionHandler: nil)
        }
    }

    private func makeTitlebarButton(symbol: String, tooltip: String, action: Selector) -> NSButton {
        let btn = NSButton(frame: .zero)
        btn.bezelStyle = .texturedRounded
        btn.isBordered = false
        btn.image = NSImage(systemSymbolName: symbol, accessibilityDescription: tooltip)
        btn.imagePosition = .imageOnly
        btn.toolTip = tooltip
        btn.target = self
        btn.action = action
        return btn
    }

    private func applyFloating(_ floating: Bool) {
        window.level = floating ? .floating : .normal
        pinButton.image = NSImage(
            systemSymbolName: floating ? "pin.fill" : "pin",
            accessibilityDescription: floating ? "已置顶" : "未置顶"
        )
        pinButton.contentTintColor = floating ? .controlAccentColor : .secondaryLabelColor
    }

    @objc private func toggleFloating() {
        let next = window.level != .floating
        UserDefaults.standard.set(next, forKey: pinDefaultsKey)
        applyFloating(next)
    }

    @objc private func dockLeft() {
        let screenFrame = (window.screen ?? NSScreen.main)?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
        let width = max(280, min(420, window.frame.width))
        let target = NSRect(x: screenFrame.minX, y: screenFrame.minY, width: width, height: screenFrame.height)
        window.setFrame(target, display: true, animate: true)
    }

    @objc private func reloadPage() {
        retryTimer?.invalidate()
        retryTimer = nil
        loadTarget()
    }

    private func loadTarget() {
        var req = URLRequest(url: targetURL, cachePolicy: .reloadIgnoringLocalAndRemoteCacheData, timeoutInterval: 5)
        req.cachePolicy = .reloadIgnoringLocalCacheData
        webView.load(req)
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        retryTimer?.invalidate()
        retryTimer = nil
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        let html = """
        <!doctype html>
        <meta charset="utf-8">
        <style>
          body { font-family: -apple-system, sans-serif; margin: 0; height: 100vh; display: flex;
                 align-items: center; justify-content: center; text-align: center; padding: 20px;
                 color: #6b7280; background: transparent; }
          @media (prefers-color-scheme: dark) { body { color: #9ca3af; } }
          h3 { margin: 0 0 8px; font-size: 14px; }
          p { margin: 0; font-size: 12px; line-height: 1.5; }
        </style>
        <div>
          <h3>正在等待 Antigravity Sidecar…</h3>
          <p>请确认 Antigravity App 已运行并启用 <code>agent-sidecar</code>。<br>每 2 秒自动重连 (<code>127.0.0.1:47891</code>)</p>
        </div>
        """
        webView.loadHTMLString(html, baseURL: nil)
        retryTimer?.invalidate()
        retryTimer = Timer.scheduledTimer(withTimeInterval: 2.0, repeats: false) { [weak self] _ in
            self?.loadTarget()
        }
    }

    private func setupMainMenu() {
        let mainMenu = NSMenu()

        let appItem = NSMenuItem()
        mainMenu.addItem(appItem)
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "重新加载", action: #selector(reloadPage), keyEquivalent: "r")
        appMenu.addItem(withTitle: "贴靠左侧", action: #selector(dockLeft), keyEquivalent: "l")
        appMenu.addItem(withTitle: "切换置顶", action: #selector(toggleFloating), keyEquivalent: "t")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "退出 AgentSessions", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        appItem.submenu = appMenu

        let editItem = NSMenuItem()
        mainMenu.addItem(editItem)
        let editMenu = NSMenu(title: "Edit")
        editMenu.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        editMenu.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        editMenu.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        editMenu.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = editMenu

        NSApp.mainMenu = mainMenu
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.regular)
let delegate = AppDelegate()
app.delegate = delegate
app.run()
