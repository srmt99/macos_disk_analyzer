// Turns a picture into the app's icon, in the shape macOS icons have: a
// rounded square with a margin and a soft shadow.
//
//     swift app/make-icon.swift picture.png app/AppIcon.icns
//
// Then run ./build-app.sh again.
import CoreGraphics
import Foundation
import ImageIO

let args = CommandLine.arguments
guard args.count == 3 else {
    fputs("usage: swift make-icon.swift <picture> <out.icns>\n", stderr)
    exit(2)
}
guard let source = CGImageSourceCreateWithURL(URL(fileURLWithPath: args[1]) as CFURL, nil),
      let picture = CGImageSourceCreateImageAtIndex(source, 0, nil)
else {
    fputs("cannot read \(args[1])\n", stderr)
    exit(1)
}

// Apple's icon grid: on a 1024 canvas the shape is 824 wide with a 185.4 corner.
func render(_ size: Int) -> CGImage {
    let unit = CGFloat(size) / 1024
    let ctx = CGContext(
        data: nil, width: size, height: size, bitsPerComponent: 8, bytesPerRow: 0,
        space: CGColorSpace(name: CGColorSpace.sRGB)!,
        bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
    ctx.interpolationQuality = .high

    let box = CGRect(x: 100 * unit, y: 100 * unit, width: 824 * unit, height: 824 * unit)
    let shape = CGPath(roundedRect: box, cornerWidth: 185.4 * unit, cornerHeight: 185.4 * unit, transform: nil)

    ctx.setShadow(offset: CGSize(width: 0, height: -10 * unit), blur: 20 * unit, color: CGColor(gray: 0, alpha: 0.3))
    ctx.beginTransparencyLayer(auxiliaryInfo: nil)
    ctx.addPath(shape)
    ctx.clip()
    // Fill the shape, cropping the longer side of the picture.
    let w = CGFloat(picture.width), h = CGFloat(picture.height)
    let scale = max(box.width / w, box.height / h)
    ctx.draw(picture, in: CGRect(x: box.midX - w * scale / 2, y: box.midY - h * scale / 2, width: w * scale, height: h * scale))
    ctx.endTransparencyLayer()
    return ctx.makeImage()!
}

let files = FileManager.default
let iconset = files.temporaryDirectory.appendingPathComponent("AppIcon-\(getpid()).iconset")
try files.createDirectory(at: iconset, withIntermediateDirectories: true)
defer { try? files.removeItem(at: iconset) }

for (points, scale) in [(16, 1), (16, 2), (32, 1), (32, 2), (128, 1), (128, 2), (256, 1), (256, 2), (512, 1), (512, 2)] {
    let name = "icon_\(points)x\(points)" + (scale == 2 ? "@2x" : "") + ".png"
    let url = iconset.appendingPathComponent(name)
    guard let out = CGImageDestinationCreateWithURL(url as CFURL, "public.png" as CFString, 1, nil) else {
        fputs("cannot write \(url.path)\n", stderr)
        exit(1)
    }
    CGImageDestinationAddImage(out, render(points * scale), nil)
    CGImageDestinationFinalize(out)
}

let iconutil = Process()
iconutil.executableURL = URL(fileURLWithPath: "/usr/bin/iconutil")
iconutil.arguments = ["-c", "icns", iconset.path, "-o", args[2]]
try iconutil.run()
iconutil.waitUntilExit()
exit(iconutil.terminationStatus)
