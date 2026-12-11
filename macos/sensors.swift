// 硬體感測器小程式：只讀 IOKit／SMC，不調風扇、不要求管理員權限。
import Foundation
import IOKit

func number(_ v: Any?) -> Double? { (v as? NSNumber)?.doubleValue }
func properties(_ entry: io_registry_entry_t) -> [String: Any] {
    var value: Unmanaged<CFMutableDictionary>?
    guard IORegistryEntryCreateCFProperties(entry, &value, kCFAllocatorDefault, 0) == KERN_SUCCESS else { return [:] }
    return value?.takeRetainedValue() as? [String: Any] ?? [:]
}
func entries(_ cls: String, _ visit: ([String: Any]) -> Void) {
    var iterator: io_iterator_t = 0
    guard IOServiceGetMatchingServices(kIOMainPortDefault, IOServiceMatching(cls), &iterator) == KERN_SUCCESS else { return }
    defer { IOObjectRelease(iterator) }
    while case let entry = IOIteratorNext(iterator), entry != 0 {
        visit(properties(entry)); IOObjectRelease(entry)
    }
}

final class SMC {
    var connection: io_connect_t = 0
    init() {
        let service = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching("AppleSMC"))
        guard service != 0 else { return }; defer { IOObjectRelease(service) }
        if IOServiceOpen(service, mach_task_self_, 0, &connection) != KERN_SUCCESS { connection = 0 }
    }
    deinit { if connection != 0 { IOServiceClose(connection) } }
    func call(_ input: [UInt8]) -> [UInt8]? {
        guard connection != 0 else { return nil }
        var output = [UInt8](repeating: 0, count: 80); var size = 80
        let result = input.withUnsafeBytes { a in output.withUnsafeMutableBytes { b in
            IOConnectCallStructMethod(connection, 2, a.baseAddress, a.count, b.baseAddress, &size)
        } }
        guard result == KERN_SUCCESS, size == 80, output[40] == 0 else { return nil }
        return output
    }
    func keys() -> [String] {
        guard let count = read("#KEY"), count >= 0, count <= 8192 else { return [] }
        var keys: [String] = []
        for i in 0..<Int(count) {
            var input = [UInt8](repeating: 0, count: 80); input[42] = 8
            for n in 0..<4 { input[44+n] = UInt8((i >> (n*8)) & 255) }
            if let output = call(input), let key = String(bytes: output[0..<4].reversed(), encoding: .ascii) { keys.append(key) }
        }
        return keys
    }
    func read(_ key: String) -> Double? {
        guard key.utf8.count == 4 else { return nil }
        var input = [UInt8](repeating: 0, count: 80)
        // SMCKeyData 的 key 為 native-endian UInt32；keyInfo 位於 28、command 位於 42。
        let chars = Array(key.utf8); input.replaceSubrange(0..<4, with: chars.reversed()); input[42] = 9
        guard let info = call(input) else { return nil }
        let size = Int(info[28]) | Int(info[29]) << 8
        guard size > 0, size <= 32 else { return nil }
        input[28] = UInt8(size); input[42] = 5
        guard let data = call(input) else { return nil }
        let type = String(bytes: info[32..<36].reversed(), encoding: .ascii) ?? ""
        let b = Array(data[48..<80])
        switch type {
        case "sp78": return Double(Int16(bitPattern: UInt16(b[0]) << 8 | UInt16(b[1]))) / 256
        case "fpe2": return Double(UInt16(b[0]) << 8 | UInt16(b[1])) / 4
        case "flt ":
            let bits = UInt32(b[0]) | UInt32(b[1]) << 8 | UInt32(b[2]) << 16 | UInt32(b[3]) << 24
            let value = Double(Float(bitPattern: bits)); return value.isFinite ? value : nil
        case "ui8 ": return Double(b[0])
        case "ui32": return Double(UInt32(b[0]) << 24 | UInt32(b[1]) << 16 | UInt32(b[2]) << 8 | UInt32(b[3]))
        case "ui16": return Double(UInt16(b[0]) << 8 | UInt16(b[1]))
        default: return nil
        }
    }
}
var result: [String: Any] = [:]
let smc = SMC()
if let count = smc.read("FNum"), count >= 0, count <= 8 {
    result["fanless"] = count == 0
    var fans: [[String: Any]] = []
    for i in 0..<Int(count) {
        if let rpm = smc.read("F\(i)Ac"), rpm >= 0, rpm <= 50000 { fans.append(["name": "風扇 \(i + 1)", "rpm": rpm]) }
    }
    result["fans"] = fans
}
func temp(_ keys: [String]) -> Double? {
    let values = keys.compactMap { smc.read($0) }.filter { $0 > 0 && $0 <= 150 }
    return values.max()
}
let sensorKeys = smc.keys()
if let v = temp(sensorKeys.filter { $0.hasPrefix("Tp") || $0.hasPrefix("Te") } + ["TC0P", "TC0D", "TC0E", "Tp01", "Tp09", "Tp0D", "Tp0H", "Tp0L", "Tp0P", "Tp0T"]) { result["cpuTemp"] = v }
if let v = temp(sensorKeys.filter { $0.hasPrefix("Tg") } + ["TG0P", "TG0D", "Tg0D", "Tg0H", "Tg0L", "Tg0T"]) { result["gpuTemp"] = v }
entries("IOAccelerator") { props in
    if result["gpuUtil"] != nil { return }
    if let perf = props["PerformanceStatistics"] as? [String: Any], let util = number(perf["Device Utilization %"]), util >= 0, util <= 100 {
        result["gpuUtil"] = util; result["gpuName"] = "GPU"
        if let used = number(perf["vramUsedBytes"]), let total = number(props["VRAM,totalMB"]), total > 0, used >= 0, used <= total * 1048576 {
            result["gpuMemUsed"] = Int64(used); result["gpuMemTotal"] = Int64(total * 1048576)
        }
    }
}
if let watts = smc.read("PSTR"), watts >= 0, watts <= 10000 { result["powerWatts"] = watts }
var readBytes: Int64 = 0, writeBytes: Int64 = 0, found = false
entries("IOBlockStorageDriver") { props in
    if let stats = props["Statistics"] as? [String: Any], let r = number(stats["Bytes (Read)"]), let w = number(stats["Bytes (Write)"]), r >= 0, w >= 0, r < 1e18, w < 1e18 {
        readBytes += Int64(r); writeBytes += Int64(w); found = true
    }
}
if found { result["diskReadBytes"] = readBytes; result["diskWriteBytes"] = writeBytes }
switch ProcessInfo.processInfo.thermalState {
case .nominal: result["thermal"] = "nominal"
case .fair: result["thermal"] = "fair"
case .serious: result["thermal"] = "serious"
case .critical: result["thermal"] = "critical"
@unknown default: break
}
if smc.connection == 0 { result["sensorNote"] = "系統未開放 SMC 感測器" }
if let data = try? JSONSerialization.data(withJSONObject: result, options: [.sortedKeys]), let text = String(data: data, encoding: .utf8) { print(text) }
