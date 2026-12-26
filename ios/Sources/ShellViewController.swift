import UIKit
import WebKit

/// ShellViewController shows the relay's tether page and nothing else. The
/// page keeps the device key in this app's own website data; the shell never
/// reads the page's storage. Its ways into the page are setting the hash to
/// a scanned pairing link's fragment, which the page then confirms, and
/// writing its load marks (ShellMarks) into an attribute of <html>, which
/// the page reports to the node with its own timings.
final class ShellViewController: UIViewController {
    fileprivate let host: String
    private var webView: WKWebView!
    private var scripts: WKUserContentController!
    private let failure = UIStackView()
    private let failureText = UILabel()
    private var terminations: [Date] = []
    private let processStart = ShellMarks.processStart()
    private var viewLoadedAt = Date()
    private var loads = 0
    private var terminatedCount = 0
    #if DEBUG
    private var debugScanDone = false
    #endif

    /// The shell's scripts run here, apart from the page's: the page cannot
    /// reach the message handler registered in this world.
    private static let world = WKContentWorld.world(name: "tether-shell")
    private static let scanMessage = "scan"

    /// While the page shows its pairing form (#pair-link), put a scan button
    /// in it. Only a real tap posts to the shell, and all it can do is open
    /// the scanner.
    private static let pairFormScript = """
    (() => {
      const id = "tether-shell-scan";
      const add = () => {
        const field = document.getElementById("pair-link");
        if (!field || document.getElementById(id)) return;
        const label = document.querySelector('label[for="pair-link"]') || field;
        const button = document.createElement("button");
        button.id = id;
        button.type = "button";
        button.className = "btn primary";
        button.textContent = "扫码配对";
        button.style.margin = "8px 0 16px";
        button.addEventListener("click", (e) => {
          if (e.isTrusted) window.webkit.messageHandlers.\(scanMessage).postMessage(null);
        });
        label.before(button);
      };
      new MutationObserver(add).observe(document.documentElement, { childList: true, subtree: true });
      add();
    })();
    """

    init(host: String) {
        self.host = host
        super.init(nibName: nil, bundle: nil)
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) is not used") }

    override func viewDidLoad() {
        super.viewDidLoad()
        viewLoadedAt = Date()
        view.backgroundColor = .systemBackground
        Self.keepWebsiteDataOutOfBackups()

        let config = WKWebViewConfiguration()
        config.limitsNavigationsToAppBoundDomains = true
        config.websiteDataStore = .default()
        config.dataDetectorTypes = []
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        scripts = config.userContentController
        scripts.add(WeakHandler(self), contentWorld: Self.world, name: Self.scanMessage)

        webView = WKWebView(frame: .zero, configuration: config)
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.allowsLinkPreview = false
        webView.allowsBackForwardNavigationGestures = false
        webView.isInspectable = false
        webView.scrollView.contentInsetAdjustmentBehavior = .never
        webView.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(webView)
        NSLayoutConstraint.activate([
            webView.topAnchor.constraint(equalTo: view.topAnchor),
            webView.bottomAnchor.constraint(equalTo: view.bottomAnchor),
            webView.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            webView.trailingAnchor.constraint(equalTo: view.trailingAnchor),
        ])
        setUpFailure()

        guard !host.isEmpty, host.range(of: #"^[a-z0-9.-]+$"#, options: .regularExpression) != nil, URL(string: "https://\(host)/") != nil else {
            showFailure("这个安装包没有配置 relay 地址。")
            return
        }
        load(reason: .open)
    }

    /// load asks the web view for the page, with this load's marks written
    /// into the document before the page's scripts run. The user scripts
    /// are set again for every load: the marks are this load's.
    private func load(reason: ShellMarks.Reason) {
        guard let origin = URL(string: "https://\(host)/") else { return }
        loads += 1
        let marks = ShellMarks(process: processStart, view: viewLoadedAt, load: Date(), loads: loads, terminated: terminatedCount, reason: reason)
        scripts.removeAllUserScripts()
        scripts.addUserScript(WKUserScript(source: marks.script, injectionTime: .atDocumentStart, forMainFrameOnly: true, in: Self.world))
        scripts.addUserScript(WKUserScript(source: Self.pairFormScript, injectionTime: .atDocumentEnd, forMainFrameOnly: true, in: Self.world))
        webView.load(URLRequest(url: origin))
    }

    /// The website data (the device key among it) stays on this phone: a
    /// restored backup starts unpaired.
    private static func keepWebsiteDataOutOfBackups() {
        guard var dir = FileManager.default.urls(for: .libraryDirectory, in: .userDomainMask).first?
            .appendingPathComponent("WebKit", isDirectory: true) else { return }
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? dir.setResourceValues(values)
    }

    private func setUpFailure() {
        failureText.numberOfLines = 0
        failureText.textAlignment = .center
        failureText.font = .preferredFont(forTextStyle: .body)
        failureText.textColor = .secondaryLabel
        var retry = UIButton.Configuration.filled()
        retry.title = "重试"
        let button = UIButton(configuration: retry, primaryAction: UIAction { [weak self] _ in self?.reload(reason: .retry) })
        failure.axis = .vertical
        failure.spacing = 16
        failure.alignment = .center
        failure.addArrangedSubview(failureText)
        failure.addArrangedSubview(button)
        failure.isHidden = true
        failure.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(failure)
        NSLayoutConstraint.activate([
            failure.centerYAnchor.constraint(equalTo: view.safeAreaLayoutGuide.centerYAnchor),
            failure.leadingAnchor.constraint(equalTo: view.layoutMarginsGuide.leadingAnchor),
            failure.trailingAnchor.constraint(equalTo: view.layoutMarginsGuide.trailingAnchor),
        ])
    }

    private func showFailure(_ text: String) {
        failureText.text = text
        failure.isHidden = false
        webView.isHidden = true
    }

    private func reload(reason: ShellMarks.Reason) {
        failure.isHidden = true
        webView.isHidden = false
        load(reason: reason)
    }

    /// presentPanel shows an alert unless something else is on screen; the
    /// caller then answers for it (a page's alert must always be answered).
    @discardableResult
    private func presentPanel(_ panel: UIAlertController) -> Bool {
        guard view.window != nil, presentedViewController == nil else { return false }
        present(panel, animated: true)
        return true
    }

    private func alert(title: String, message: String) {
        let a = UIAlertController(title: title, message: message, preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "好", style: .default))
        presentPanel(a)
    }

    // MARK: scanning

    fileprivate func scan() {
        guard view.window != nil, presentedViewController == nil else { return }
        let scanner = ScannerViewController()
        scanner.onResult = { [weak self, weak scanner] text in
            scanner?.dismiss(animated: true) {
                if let text { self?.deliver(text) }
            }
        }
        scanner.modalPresentationStyle = .fullScreen
        present(scanner, animated: true)
    }

    private func deliver(_ text: String) {
        guard let fragment = PairLink.fragment(fromScanned: text, host: host) else {
            alert(title: "不是这台 relay 的配对链接", message: "请扫描电脑上 tether pair 显示的二维码。")
            return
        }
        webView.callAsyncJavaScript("location.hash = fragment;", arguments: ["fragment": fragment], in: nil, in: .page) { [weak self] result in
            if case .failure = result {
                self?.alert(title: "没能把配对链接交给页面", message: "请重试，或在页面里粘贴链接。")
            }
        }
    }
}

extension ShellViewController: WKNavigationDelegate {
    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction, decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let url = action.request.url else { return decisionHandler(.cancel) }
        if PairLink.isRelayPage(url, host: host) { return decisionHandler(.allow) }
        decisionHandler(.cancel)
        if action.navigationType == .linkActivated, url.scheme?.lowercased() == "https" {
            UIApplication.shared.open(url)
        }
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        failure.isHidden = true
        webView.isHidden = false
        #if DEBUG
        // Simulators have no camera: `-TetherScanned <text>` stands in for one scan.
        if !debugScanDone, let text = UserDefaults.standard.string(forKey: "TetherScanned") {
            debugScanDone = true
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) { self.deliver(text) }
        }
        #endif
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        loadFailed(error)
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        loadFailed(error)
    }

    private func loadFailed(_ error: Error) {
        let e = error as NSError
        if e.domain == NSURLErrorDomain, e.code == NSURLErrorCancelled { return }
        // 102: the load was interrupted by a navigation policy change (a cancelled link).
        if e.domain == "WebKitErrorDomain", e.code == 102 { return }
        showFailure("连不上 \(host)：\(e.localizedDescription)")
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        let now = Date()
        terminatedCount += 1
        terminations = terminations.filter { now.timeIntervalSince($0) < 60 } + [now]
        if terminations.count >= 3 {
            terminations = []
            showFailure("页面接连出错退出了。")
        } else {
            reload(reason: .terminated)
        }
    }
}

extension ShellViewController: WKUIDelegate {
    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration, for action: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        guard let url = action.request.url else { return nil }
        if PairLink.isRelayPage(url, host: host) {
            webView.load(action.request)
        } else if url.scheme?.lowercased() == "https" {
            UIApplication.shared.open(url)
        }
        return nil
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping () -> Void) {
        let a = UIAlertController(title: host, message: message, preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "好", style: .default) { _ in completionHandler() })
        if !presentPanel(a) { completionHandler() }
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        let a = UIAlertController(title: host, message: message, preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "取消", style: .cancel) { _ in completionHandler(false) })
        a.addAction(UIAlertAction(title: "确定", style: .default) { _ in completionHandler(true) })
        if !presentPanel(a) { completionHandler(false) }
    }
}

/// WeakHandler keeps the user content controller, which retains its
/// handlers, from keeping the shell alive.
private final class WeakHandler: NSObject, WKScriptMessageHandler {
    private weak var shell: ShellViewController?

    init(_ shell: ShellViewController) { self.shell = shell }

    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        guard message.frameInfo.isMainFrame, let url = message.frameInfo.request.url, let shell, PairLink.isRelayPage(url, host: shell.host) else { return }
        shell.scan()
    }
}
