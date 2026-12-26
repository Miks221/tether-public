import AVFoundation
import UIKit

/// ScannerViewController reads one QR code with the camera and hands its text
/// to onResult (nil when the user cancels). It keeps nothing.
final class ScannerViewController: UIViewController {
    var onResult: ((String?) -> Void)?

    private let session = AVCaptureSession()
    private let sessionQueue = DispatchQueue(label: "tether.scanner")
    private var preview: AVCaptureVideoPreviewLayer?
    private var done = false

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .black

        let hint = UILabel()
        hint.text = "扫描电脑终端里 tether pair 显示的二维码"
        hint.textColor = .white
        hint.font = .preferredFont(forTextStyle: .headline)
        hint.numberOfLines = 0
        hint.textAlignment = .center
        var cancelConfig = UIButton.Configuration.filled()
        cancelConfig.title = "取消"
        cancelConfig.baseBackgroundColor = .secondarySystemBackground
        cancelConfig.baseForegroundColor = .label
        let cancel = UIButton(configuration: cancelConfig, primaryAction: UIAction { [weak self] _ in self?.finish(nil) })
        for v in [hint, cancel] as [UIView] {
            v.translatesAutoresizingMaskIntoConstraints = false
            view.addSubview(v)
        }
        NSLayoutConstraint.activate([
            hint.topAnchor.constraint(equalTo: view.safeAreaLayoutGuide.topAnchor, constant: 24),
            hint.leadingAnchor.constraint(equalTo: view.layoutMarginsGuide.leadingAnchor),
            hint.trailingAnchor.constraint(equalTo: view.layoutMarginsGuide.trailingAnchor),
            cancel.bottomAnchor.constraint(equalTo: view.safeAreaLayoutGuide.bottomAnchor, constant: -24),
            cancel.centerXAnchor.constraint(equalTo: view.centerXAnchor),
        ])
    }

    override func viewDidAppear(_ animated: Bool) {
        super.viewDidAppear(animated)
        switch AVCaptureDevice.authorizationStatus(for: .video) {
        case .authorized:
            start()
        case .notDetermined:
            AVCaptureDevice.requestAccess(for: .video) { granted in
                DispatchQueue.main.async { granted ? self.start() : self.denied() }
            }
        default:
            denied()
        }
    }

    override func viewWillDisappear(_ animated: Bool) {
        super.viewWillDisappear(animated)
        sessionQueue.async { [session] in
            if session.isRunning { session.stopRunning() }
        }
    }

    override func viewDidLayoutSubviews() {
        super.viewDidLayoutSubviews()
        preview?.frame = view.bounds
    }

    private func start() {
        guard preview == nil else { return }
        guard let camera = AVCaptureDevice.default(for: .video),
              let input = try? AVCaptureDeviceInput(device: camera),
              session.canAddInput(input)
        else {
            unavailable()
            return
        }
        session.addInput(input)
        let output = AVCaptureMetadataOutput()
        guard session.canAddOutput(output) else {
            unavailable()
            return
        }
        session.addOutput(output)
        output.setMetadataObjectsDelegate(self, queue: .main)
        output.metadataObjectTypes = [.qr]

        let layer = AVCaptureVideoPreviewLayer(session: session)
        layer.videoGravity = .resizeAspectFill
        layer.frame = view.bounds
        view.layer.insertSublayer(layer, at: 0)
        preview = layer
        sessionQueue.async { [session] in session.startRunning() }
    }

    private func denied() {
        let a = UIAlertController(title: "没有相机权限", message: "在 设置 → tether 里打开相机，或回到页面粘贴配对链接。", preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "去设置", style: .default) { [weak self] _ in
            if let url = URL(string: UIApplication.openSettingsURLString) { UIApplication.shared.open(url) }
            self?.finish(nil)
        })
        a.addAction(UIAlertAction(title: "取消", style: .cancel) { [weak self] _ in self?.finish(nil) })
        present(a, animated: true)
    }

    private func unavailable() {
        let a = UIAlertController(title: "相机不可用", message: "回到页面粘贴配对链接。", preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "好", style: .default) { [weak self] _ in self?.finish(nil) })
        present(a, animated: true)
    }

    private func finish(_ text: String?) {
        guard !done else { return }
        done = true
        onResult?(text)
    }
}

extension ScannerViewController: AVCaptureMetadataOutputObjectsDelegate {
    func metadataOutput(_ output: AVCaptureMetadataOutput, didOutput objects: [AVMetadataObject], from connection: AVCaptureConnection) {
        guard !done,
              let code = objects.lazy.compactMap({ $0 as? AVMetadataMachineReadableCodeObject }).first(where: { $0.type == .qr }),
              let text = code.stringValue
        else { return }
        UINotificationFeedbackGenerator().notificationOccurred(.success)
        finish(text)
    }
}
