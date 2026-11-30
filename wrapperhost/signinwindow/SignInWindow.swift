import AppKit
import WebKit

struct SignInStrings {
    let chinese: Bool

    var windowTitle: String { chinese ? "登录 Apple Music" : "Sign in to Apple Music" }
    var quit: String { chinese ? "退出" : "Quit" }
    var edit: String { chinese ? "编辑" : "Edit" }
    var undo: String { chinese ? "撤销" : "Undo" }
    var redo: String { chinese ? "重做" : "Redo" }
    var cut: String { chinese ? "剪切" : "Cut" }
    var copy: String { chinese ? "拷贝" : "Copy" }
    var paste: String { chinese ? "粘贴" : "Paste" }
    var selectAll: String { chinese ? "全选" : "Select All" }
}

struct LaunchOptions {
    let url: URL
    let lang: String
    let appearance: String

    static func parse(_ arguments: [String]) -> LaunchOptions? {
        var positional: [String] = []
        var lang = "en"
        var appearance = "system"
        var index = 1
        while index < arguments.count {
            let arg = arguments[index]
            if arg == "--lang", index + 1 < arguments.count {
                lang = arguments[index + 1]
                index += 2
            } else if arg.hasPrefix("--lang=") {
                lang = String(arg.dropFirst("--lang=".count))
                index += 1
            } else if arg == "--appearance", index + 1 < arguments.count {
                appearance = arguments[index + 1].lowercased()
                index += 2
            } else if arg.hasPrefix("--appearance=") {
                appearance = String(arg.dropFirst("--appearance=".count)).lowercased()
                index += 1
            } else if arg.hasPrefix("--") {
                index += 1
            } else {
                positional.append(arg)
                index += 1
            }
        }
        guard let rawURL = positional.first,
              let url = URL(string: rawURL),
              isLoopbackHTTP(url) else {
            return nil
        }
        return LaunchOptions(url: url, lang: normalizedLanguage(lang), appearance: appearance)
    }
}

func normalizedLanguage(_ lang: String) -> String {
    lang.lowercased().hasPrefix("zh") ? "zh-CN" : "en"
}

func isLoopbackHTTP(_ url: URL) -> Bool {
    url.scheme == "http" && url.host == "127.0.0.1" && url.user == nil && url.password == nil
}

func sameLoopbackOrigin(_ url: URL, as initial: URL) -> Bool {
    isLoopbackHTTP(url) && url.port == initial.port
}

@MainActor
final class SignInController: NSObject, NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKScriptMessageHandler {
    let initialURL: URL
    let strings: SignInStrings
    let appearance: String
    var window: NSWindow?
    var webView: WKWebView?
    var succeeded = false
    var finished = false

    init(options: LaunchOptions) {
        initialURL = options.url
        let chinese = options.lang == "zh-CN"
        strings = SignInStrings(chinese: chinese)
        appearance = options.appearance
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        if appearance == "dark" {
            NSApp.appearance = NSAppearance(named: .darkAqua)
        } else if appearance == "light" {
            NSApp.appearance = NSAppearance(named: .aqua)
        }
        installMenus()

        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 420, height: 560),
            styleMask: [.titled, .closable],
            backing: .buffered,
            defer: false
        )
        window.title = strings.windowTitle
        window.isReleasedWhenClosed = false
        window.collectionBehavior = [.canJoinAllSpaces]
        window.delegate = self
        window.contentMinSize = NSSize(width: 420, height: 560)
        window.contentMaxSize = NSSize(width: 420, height: 560)

        let contentController = WKUserContentController()
        contentController.add(self, name: "signIn")
        let configuration = WKWebViewConfiguration()
        configuration.userContentController = contentController
        configuration.websiteDataStore = .nonPersistent()
        configuration.preferences.javaScriptCanOpenWindowsAutomatically = false

        let webView = WKWebView(frame: .zero, configuration: configuration)
        webView.navigationDelegate = self
        webView.allowsMagnification = false
        webView.setValue(false, forKey: "drawsBackground")
        window.contentView = webView
        self.window = window
        self.webView = webView

        window.center()
        window.makeKeyAndOrderFront(nil)
        window.orderFrontRegardless()
        NSApp.activate(ignoringOtherApps: true)
        DispatchQueue.main.async {
            NSApp.activate(ignoringOtherApps: true)
            window.makeKeyAndOrderFront(nil)
            window.orderFrontRegardless()
        }
        webView.load(URLRequest(url: initialURL, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30))
    }

    func installMenus() {
        let mainMenu = NSMenu()
        let appItem = NSMenuItem()
        mainMenu.addItem(appItem)
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "\(strings.quit) \(strings.windowTitle)", action: NSSelectorFromString("terminate:"), keyEquivalent: "q")
        appItem.submenu = appMenu

        let editItem = NSMenuItem()
        mainMenu.addItem(editItem)
        let editMenu = NSMenu(title: strings.edit)
        addEditItem(to: editMenu, title: strings.undo, selector: "undo:", key: "z")
        addEditItem(to: editMenu, title: strings.redo, selector: "redo:", key: "Z")
        editMenu.addItem(.separator())
        addEditItem(to: editMenu, title: strings.cut, selector: "cut:", key: "x")
        addEditItem(to: editMenu, title: strings.copy, selector: "copy:", key: "c")
        addEditItem(to: editMenu, title: strings.paste, selector: "paste:", key: "v")
        addEditItem(to: editMenu, title: strings.selectAll, selector: "selectAll:", key: "a")
        editItem.submenu = editMenu
        NSApp.mainMenu = mainMenu
    }

    func addEditItem(to menu: NSMenu, title: String, selector: String, key: String) {
        let item = NSMenuItem(title: title, action: NSSelectorFromString(selector), keyEquivalent: key)
        item.target = nil
        menu.addItem(item)
    }

    func finish(_ status: Int32) {
        guard !finished else { return }
        finished = true
        exit(status)
    }

    func windowWillClose(_ notification: Notification) {
        finish(succeeded ? 0 : 1)
    }

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
        guard message.name == "signIn" else { return }
        var success = false
        if let body = message.body as? [String: Any] {
            success = body["status"] as? String == "success"
        } else if let body = message.body as? String {
            success = body == "success"
        }
        guard success, !succeeded else { return }
        succeeded = true
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.55) { [weak self] in
            guard let self else { return }
            self.window?.close()
            self.finish(0)
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction, decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let url = navigationAction.request.url else {
            decisionHandler(.cancel)
            return
        }
        if navigationAction.targetFrame?.isMainFrame == false {
            decisionHandler(.cancel)
            return
        }
        if sameLoopbackOrigin(url, as: initialURL) {
            decisionHandler(.allow)
            return
        }
        decisionHandler(.cancel)
        guard navigationAction.navigationType == .linkActivated || navigationAction.targetFrame == nil,
              url.scheme == "http" || url.scheme == "https" else {
            return
        }
        NSWorkspace.shared.open(url)
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationResponse: WKNavigationResponse, decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void) {
        if navigationResponse.isForMainFrame, let url = navigationResponse.response.url, sameLoopbackOrigin(url, as: initialURL) {
            decisionHandler(.allow)
        } else {
            decisionHandler(.cancel)
        }
    }
}

func usage() -> Never {
    FileHandle.standardError.write(Data("usage: wrapper-signin <loopback-url> [--lang en|zh-CN] [--appearance system|light|dark]\n".utf8))
    exit(2)
}

@main
struct SignInApplication {
    @MainActor
    static func main() {
        guard let options = LaunchOptions.parse(CommandLine.arguments) else {
            usage()
        }
        let application = NSApplication.shared
        let controller = SignInController(options: options)
        application.setActivationPolicy(.regular)
        application.delegate = controller
        withExtendedLifetime(controller) {
            application.run()
        }
    }
}
