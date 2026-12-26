import XCTest
@testable import Tether

final class PairLinkTests: XCTestCase {
    private let host = "relay.example.com"
    private let frag = "pair=eyJuIjoiZGV2X0EiLCJrIjoiYWJjIn0.c2VjcmV0"

    func testTakesTheFragmentOfThisRelaysLink() {
        XCTAssertEqual(PairLink.fragment(fromScanned: "https://relay.example.com/#\(frag)", host: host), "#" + frag)
        XCTAssertEqual(PairLink.fragment(fromScanned: "  HTTPS://Relay.Example.COM/#\(frag)\n", host: host), "#" + frag)
        XCTAssertEqual(PairLink.fragment(fromScanned: "https://relay.example.com/#\(frag)", host: "RELAY.example.com"), "#" + frag)
    }

    func testRefusesAnythingElse() {
        let refused = [
            "",
            "hello",
            "#\(frag)",
            "http://relay.example.com/#\(frag)",
            "wss://relay.example.com/#\(frag)",
            "https://other.example.com/#\(frag)",
            "https://relay.example.com.evil.test/#\(frag)",
            "https://evil.test/relay.example.com/#\(frag)",
            "https://relay.example.com@evil.test/#\(frag)",
            "https://user@relay.example.com/#\(frag)",
            "https://user:pw@relay.example.com/#\(frag)",
            "https://relay.example.com:443/#\(frag)",
            "https://relay.example.com:8443/#\(frag)",
            "https://relay.example.com/?x=1#\(frag)",
            "https://relay.example.com/app/#\(frag)",
            "https://relay.example.com#\(frag)",
            "https://relay.example.com/",
            "https://relay.example.com/#",
            "https://relay.example.com/#pair=",
            "https://relay.example.com/#/new",
            "https://relay.example.com/#xpair=abc",
            "https://relay.example.com/#" + frag + String(repeating: "a", count: PairLink.maxLength),
        ]
        for text in refused {
            XCTAssertNil(PairLink.fragment(fromScanned: text, host: host), text)
        }
        XCTAssertNil(PairLink.fragment(fromScanned: "https://relay.example.com/#\(frag)", host: ""))
    }

    func testRelayPages() {
        let ok = ["https://relay.example.com/", "https://RELAY.example.com/app/app.js", "https://relay.example.com:443/#/new"]
        for s in ok {
            XCTAssertTrue(PairLink.isRelayPage(URL(string: s)!, host: host), s)
        }
        let no = [
            "http://relay.example.com/",
            "https://relay.example.com:8443/",
            "https://other.example.com/",
            "https://relay.example.com.evil.test/",
            "https://u@relay.example.com/",
            "about:blank",
            "tel:123",
        ]
        for s in no {
            XCTAssertFalse(PairLink.isRelayPage(URL(string: s)!, host: host), s)
        }
    }
}
