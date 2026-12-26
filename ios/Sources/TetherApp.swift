import SwiftUI

@main
struct TetherApp: App {
    var body: some Scene {
        WindowGroup {
            Shell().ignoresSafeArea()
        }
    }
}

private struct Shell: UIViewControllerRepresentable {
    func makeUIViewController(context: Context) -> UIViewController {
        let host = (Bundle.main.object(forInfoDictionaryKey: "TetherRelayHost") as? String ?? "").lowercased()
        return ShellViewController(host: host)
    }

    func updateUIViewController(_ controller: UIViewController, context: Context) {}
}
