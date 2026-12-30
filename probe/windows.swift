import Foundation
import CoreGraphics
let windows = CGWindowListCopyWindowInfo(.optionOnScreenOnly, kCGNullWindowID) as? [[String:Any]] ?? []
for w in windows where (w["kCGWindowOwnerPID"] as? NSNumber)?.stringValue == CommandLine.arguments[1] {
 print(w["kCGWindowNumber"]!)
}
import ApplicationServices
let app = AXUIElementCreateApplication(Int32(CommandLine.arguments[1])!)
func read(_ el: AXUIElement,_ name: String) -> CFTypeRef? {
 var val: CFTypeRef?
 let code=AXUIElementCopyAttributeValue(el,name as CFString,&val)
 if code != .success && name == "AXWindows" {print("AXWindows error",code.rawValue)}
 return val
}
func walk(_ el: AXUIElement,_ depth: Int){
 if depth>20 {return}
 if read(el,"AXRole") as? String == "AXWebArea" {return}
 for name in ["AXTitle","AXValue","AXDescription"] {
  if let s=read(el,name) as? String, !s.isEmpty {print(String(s.prefix(140)))}
 }
 for child in read(el,depth==0 ? "AXWindows":"AXChildren") as? [AXUIElement] ?? [] {walk(child,depth+1)}
}
walk(app,0)
