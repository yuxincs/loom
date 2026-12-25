import SwiftUI
import VisionKit

struct DocumentScanner: UIViewControllerRepresentable {
    let finish: (Result<VNDocumentCameraScan, Error>?) -> Void

    func makeCoordinator() -> Coordinator { Coordinator(finish: finish) }

    func makeUIViewController(context: Context) -> VNDocumentCameraViewController {
        let scanner = VNDocumentCameraViewController()
        scanner.delegate = context.coordinator
        return scanner
    }

    func updateUIViewController(_ scanner: VNDocumentCameraViewController, context: Context) {}

    final class Coordinator: NSObject, VNDocumentCameraViewControllerDelegate {
        private let finish: (Result<VNDocumentCameraScan, Error>?) -> Void

        init(finish: @escaping (Result<VNDocumentCameraScan, Error>?) -> Void) {
            self.finish = finish
        }

        func documentCameraViewController(
            _ controller: VNDocumentCameraViewController, didFinishWith scan: VNDocumentCameraScan
        ) {
            finish(.success(scan))
        }

        func documentCameraViewController(
            _ controller: VNDocumentCameraViewController, didFailWithError error: Error
        ) {
            finish(.failure(error))
        }

        func documentCameraViewControllerDidCancel(_ controller: VNDocumentCameraViewController) {
            finish(nil)
        }
    }
}
