# Third-Party Notices

DJOneHub for macOS includes **libusb 1.0.30**, distributed under the GNU Lesser General Public License, version 2.1 or later.

- Project: <https://libusb.info/>
- Source: <https://github.com/libusb/libusb/releases/tag/v1.0.30>
- License text: `licenses/libusb-COPYING`

The experimental macOS VoLTE audio bridge uses `github.com/gen2brain/malgo`
(The Unlicense), which embeds miniaudio (public domain or MIT-0).

- malgo source: <https://github.com/gen2brain/malgo>
- miniaudio source: <https://github.com/mackron/miniaudio>

DJOneHub can optionally download a QDC507 voice runtime directly from MaVo at
pinned commit `0443dfdaf8aec086fd76ba2ee9152fd908114524`. These files are not
bundled in this release. The user-space helper is MIT licensed; the two
loadable kernel modules are identified upstream as GPL-2.0. DJOneHub downloads
and verifies the accompanying license and manifest files together with the
runtime payload.

- MaVo source: <https://github.com/moluncn/mavo/tree/0443dfdaf8aec086fd76ba2ee9152fd908114524/Resources/ModuleVoice>

DJOneHub is distributed under the terms in `LICENSE`, including its required upstream notice.

The native macOS call and SMS notifier is adapted from the notifier in
`rogerbush007-a11y/DJOneHub-mac-enhanced`, distributed under the same
PolyForm Noncommercial License 1.0.0 used by DJOneHub.

- Source: <https://github.com/rogerbush007-a11y/DJOneHub-mac-enhanced>
