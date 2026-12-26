import XCTest
@testable import Tether

final class ShellMarksTests: XCTestCase {
    private let t0 = Date(timeIntervalSince1970: 1_800_000_000.1234)

    func testJSONIsIntegersAndAReasonWord() throws {
        let marks = ShellMarks(process: t0, view: t0.addingTimeInterval(0.9), load: t0.addingTimeInterval(1.1), loads: 2, terminated: 1, reason: .terminated)
        XCTAssertEqual(marks.json, #"{"process":1800000000123,"view":1800000001023,"load":1800000001223,"loads":2,"terminated":1,"reason":"terminated"}"#)
        let parsed = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(marks.json.utf8)) as? [String: Any])
        XCTAssertEqual(parsed["process"] as? Int64, 1_800_000_000_123)
        XCTAssertEqual(parsed["reason"] as? String, "terminated")
        XCTAssertEqual(Set(parsed.keys), ["process", "view", "load", "loads", "terminated", "reason"])
    }

    func testWithoutAProcessStartAndWithBadCounts() {
        let marks = ShellMarks(process: nil, view: t0, load: t0, loads: -3, terminated: -1, reason: .open)
        XCTAssertEqual(marks.json, #"{"view":1800000000123,"load":1800000000123,"loads":0,"terminated":0,"reason":"open"}"#)
        XCTAssertFalse(marks.json.contains("process"))
    }

    func testScriptCarriesTheJSONForTheAttribute() {
        let marks = ShellMarks(process: t0, view: t0, load: t0, loads: 1, terminated: 0, reason: .retry)
        let script = marks.script
        XCTAssertTrue(script.contains("const v = '\(marks.json)';"))
        XCTAssertTrue(script.contains(#"setAttribute("data-tether-shell", v)"#))
        XCTAssertTrue(script.contains("DOMContentLoaded"))
        // the JSON never needs escaping inside the single-quoted literal
        XCTAssertNil(marks.json.rangeOfCharacter(from: CharacterSet(charactersIn: "'\\\n<>&")))
    }

    func testProcessStartIsInThePastAndRecent() throws {
        let start = try XCTUnwrap(ShellMarks.processStart())
        XCTAssertLessThanOrEqual(start, Date())
        XCTAssertGreaterThan(start, Date().addingTimeInterval(-24 * 3600))
    }
}
