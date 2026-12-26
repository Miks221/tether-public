import Foundation

/// ShellMarks is what the shell knows of a load before the page runs: when
/// the process started, when the shell's view loaded (the web view was
/// made), when the page was asked for, how many loads this process has made
/// and why this one. The shell writes it, as JSON of epoch milliseconds,
/// into data-tether-shell on the page's <html>; the page reports it to the
/// node with its own timings (client.metrics), which is how the white time
/// between the app icon and the page shows up in `tether loads`.
struct ShellMarks: Equatable {
    /// Why a load was made, as the page reports it.
    enum Reason: String {
        case open        // the shell started
        case retry       // the retry button after a failed load
        case terminated  // the web content process was terminated
    }

    var process: Date?   // the process started, by the kernel; nil when it cannot be read
    var view: Date       // the shell's view loaded
    var load: Date       // the web view was asked for the page
    var loads: Int       // loads in this process so far, this one included
    var terminated: Int  // web content process terminations in this process so far
    var reason: Reason

    /// json is the attribute's value: integers (epoch milliseconds and
    /// counts) and one of the reason words, nothing else.
    var json: String {
        var fields: [String] = []
        if let process { fields.append("\"process\":\(Self.ms(process))") }
        fields.append("\"view\":\(Self.ms(view))")
        fields.append("\"load\":\(Self.ms(load))")
        fields.append("\"loads\":\(max(loads, 0))")
        fields.append("\"terminated\":\(max(terminated, 0))")
        fields.append("\"reason\":\"\(reason.rawValue)\"")
        return "{" + fields.joined(separator: ",") + "}"
    }

    /// script sets the attribute as soon as the document element exists.
    /// The JSON is digits, letters, quotes, colons, commas and braces, so
    /// it sits in a single-quoted JavaScript string as it is.
    var script: String {
        """
        (() => {
          const v = '\(json)';
          const put = () => {
            const h = document.documentElement;
            if (h) h.setAttribute("data-tether-shell", v);
            else document.addEventListener("DOMContentLoaded", put, { once: true });
          };
          put();
        })();
        """
    }

    static func ms(_ d: Date) -> Int64 { Int64((d.timeIntervalSince1970 * 1000).rounded()) }

    /// processStart is when this process started, as the kernel recorded it
    /// (before main, dyld included); nil when sysctl refuses.
    static func processStart() -> Date? {
        var info = kinfo_proc()
        var size = MemoryLayout<kinfo_proc>.stride
        var mib: [Int32] = [CTL_KERN, KERN_PROC, KERN_PROC_PID, getpid()]
        guard sysctl(&mib, u_int(mib.count), &info, &size, nil, 0) == 0, size > 0 else { return nil }
        let tv = info.kp_proc.p_starttime
        guard tv.tv_sec > 0 else { return nil }
        return Date(timeIntervalSince1970: TimeInterval(tv.tv_sec) + TimeInterval(tv.tv_usec) / 1_000_000)
    }
}
