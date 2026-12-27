//! Rune clips the content, but the opaque setup surface still owns the
//! pixels outside the curve. Clip the HWND too, including its hit region.
use windows_sys::Win32::Foundation::{HWND, LPARAM, LRESULT, RECT, WPARAM};
use windows_sys::Win32::Graphics::Gdi::{CreateRoundRectRgn, DeleteObject, SetWindowRgn};
use windows_sys::Win32::UI::HiDpi::GetDpiForWindow;
use windows_sys::Win32::UI::Shell::{DefSubclassProc, RemoveWindowSubclass, SetWindowSubclass};
use windows_sys::Win32::UI::WindowsAndMessaging::{GetWindowRect, SIZE_MINIMIZED, WM_NCDESTROY, WM_SIZE};

pub(super) fn install(handle: &rune::WindowHandle) {
    let _ = handle.with_raw_handle(|handle| {
        if let rune::raw_window_handle::RawWindowHandle::Win32(window) = handle.as_raw() {
            let hwnd = window.hwnd.get() as HWND;
            // SAFETY: Rune invokes on_window on the live window's UI thread.
            unsafe {
                SetWindowSubclass(hwnd, Some(subclass), 1, 0);
                apply(hwnd);
            }
        }
    });
}

unsafe extern "system" fn subclass(hwnd: HWND, msg: u32, wp: WPARAM, lp: LPARAM, id: usize, _: usize) -> LRESULT {
    // SAFETY: Windows supplies the live HWND and message on its owning thread.
    unsafe {
        if msg == WM_NCDESTROY {
            RemoveWindowSubclass(hwnd, Some(subclass), id);
        } else if msg == WM_SIZE && wp != SIZE_MINIMIZED as usize {
            // Moving between displays resizes even a fixed logical window.
            apply(hwnd);
        }
        DefSubclassProc(hwnd, msg, wp, lp)
    }
}

unsafe fn apply(hwnd: HWND) {
    // SAFETY: The caller owns the live window. Windows takes ownership of
    // the new region only when SetWindowRgn succeeds.
    unsafe {
        let mut rect = RECT::default();
        if GetWindowRect(hwnd, &mut rect) == 0 {
            return;
        }
        let diameter = (2.0 * super::theme().radius_xl() * GetDpiForWindow(hwnd) as f32 / 96.0).round() as i32;
        // GDI excludes the bottom and right edges of its rounded rectangle.
        let region = CreateRoundRectRgn(0, 0, rect.right - rect.left + 1, rect.bottom - rect.top + 1, diameter, diameter);
        if !region.is_null() && SetWindowRgn(hwnd, region, 1) == 0 {
            DeleteObject(region);
        }
    }
}
