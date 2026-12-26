import Foundation

/// PairLink picks the fragment ("#pair=…") out of a scanned pairing link for
/// the relay at host. It only checks that the link is that relay's page; the
/// page parses and checks the fragment itself.
enum PairLink {
    /// As long as the CLI accepts a link (cmd/tether maxPairLink).
    static let maxLength = 8 << 10

    static func fragment(fromScanned text: String, host: String) -> String? {
        let s = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !host.isEmpty, !s.isEmpty, s.utf8.count <= maxLength,
              let c = URLComponents(string: s),
              c.scheme?.lowercased() == "https",
              c.percentEncodedHost?.lowercased() == host.lowercased(),
              c.port == nil, c.percentEncodedUser == nil, c.percentEncodedPassword == nil,
              c.percentEncodedQuery == nil, c.percentEncodedPath == "/",
              let f = c.percentEncodedFragment, f.hasPrefix("pair="), f.count > "pair=".count
        else { return nil }
        return "#" + f
    }

    /// isRelayPage tells whether url is a page of the relay at host.
    static func isRelayPage(_ url: URL, host: String) -> Bool {
        guard let c = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return false }
        return c.scheme?.lowercased() == "https"
            && c.percentEncodedHost?.lowercased() == host.lowercased()
            && (c.port == nil || c.port == 443)
            && c.percentEncodedUser == nil && c.percentEncodedPassword == nil
    }
}
