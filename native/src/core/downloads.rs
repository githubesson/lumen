//! Browser-style numbered names for Downloads. A user-chosen destination
//! (the video picker) is replaced only once its new file is complete.
use std::fs::{self, File};
use std::io::{self, Write};
use std::path::{Path, PathBuf};

use crate::api::{ApiError, ApiResult, Client};

fn file_error(error: io::Error) -> ApiError {
    ApiError::transport(error.to_string())
}

fn downloads() -> PathBuf {
    dirs::download_dir().unwrap_or_else(std::env::temp_dir)
}

pub fn save_to_downloads(name: &str, bytes: &[u8]) -> ApiResult<()> {
    save_in(&downloads(), name, |file| file.write_all(bytes).map_err(file_error))
}

pub fn download(client: &Client, url: &str, name: &str) -> ApiResult<()> {
    save_in(&downloads(), name, |file| client.download(url, file))
}

fn save_in(dir: &Path, name: &str, write: impl FnOnce(&mut File) -> ApiResult<()>) -> ApiResult<()> {
    let (mut file, path) = create_numbered(dir, name).map_err(file_error)?;
    let result = write(&mut file);
    drop(file);
    if result.is_err() {
        let _ = fs::remove_file(path);
    }
    result
}

/// Reserve a sanitized name atomically, including for simultaneous downloads.
pub(crate) fn create_numbered(dir: &Path, name: &str) -> io::Result<(File, PathBuf)> {
    let (stem, ext) = name.rfind('.').filter(|i| *i != 0).map(|i| name.split_at(i)).unwrap_or((name, ""));
    for i in 0..10_000 {
        let path = if i == 0 { dir.join(name) } else { dir.join(format!("{stem} ({i}){ext}")) };
        match File::create_new(&path) {
            Ok(f) => return Ok((f, path)),
            Err(e) if e.kind() == io::ErrorKind::AlreadyExists => continue,
            Err(e) => return Err(e),
        }
    }
    Err(io::Error::new(io::ErrorKind::AlreadyExists, "Could not choose a unique filename"))
}

pub fn download_to_path(client: &Client, url: &str, target: &Path) -> ApiResult<()> {
    let tmp = target.with_file_name(format!(".lumen-{}.part", uuid::Uuid::new_v4()));
    let mut file = File::create_new(&tmp).map_err(file_error)?;
    let result = client.download(url, &mut file);
    drop(file);
    let result = result.and_then(|()| fs::rename(&tmp, target).map_err(file_error));
    if result.is_err() {
        let _ = fs::remove_file(tmp);
    }
    result
}

#[cfg(test)]
mod bench;

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res, temp_path};

    #[test]
    fn numbered_saves_reserve_names_and_remove_partial_files() {
        let dir = temp_path("numbered");
        fs::create_dir_all(&dir).unwrap();
        let write = |bytes: &[u8]| save_in(&dir, "Song.flac", |f| f.write_all(bytes).map_err(file_error));
        write(b"original").unwrap();
        write(b"copy").unwrap();
        save_in(&dir, "Song.flac", |f| {
            f.write_all(b"partial").unwrap();
            Err(ApiError::transport("disk full"))
        }).unwrap_err();
        assert_eq!(fs::read(dir.join("Song.flac")).unwrap(), b"original");
        assert_eq!(fs::read(dir.join("Song (1).flac")).unwrap(), b"copy");
        assert_eq!(fs::read_dir(&dir).unwrap().count(), 2);
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn only_a_complete_response_replaces_the_chosen_file() {
        let dir = temp_path("download-test");
        fs::create_dir_all(&dir).unwrap();
        let target = dir.join("video.mp4");
        fs::write(&target, b"old").unwrap();
        let server = MockServer::start(vec![
            Res::new(401).body("please log in"),
            Res::new(200).bytes(vec![0, 1, 2, 255]),
        ]);
        let client = server.client();
        let error = download_to_path(&client, "/video", &target).unwrap_err();
        assert!(error.is_unauthorized() && client.take_unauthorized());
        assert_eq!(fs::read(&target).unwrap(), b"old");
        assert_eq!(fs::read_dir(&dir).unwrap().count(), 1);
        download_to_path(&client, "/video", &target).unwrap();
        assert_eq!(fs::read(&target).unwrap(), [0, 1, 2, 255]);
        assert_eq!(fs::read_dir(&dir).unwrap().count(), 1);
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn a_truncated_transfer_does_not_replace_the_original() {
        use std::io::{BufRead, BufReader};
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let client = Client::new(&format!("http://{}", listener.local_addr().unwrap()), None);
        let server = std::thread::spawn(move || {
            let (mut socket, _) = listener.accept().unwrap();
            assert!(BufReader::new(&socket).lines().any(|line| line.unwrap().is_empty()));
            socket.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 100\r\nConnection: close\r\n\r\nshort").unwrap();
        });
        let dir = temp_path("incomplete");
        fs::create_dir_all(&dir).unwrap();
        let target = dir.join("video.mp4");
        fs::write(&target, b"keep").unwrap();
        download_to_path(&client, "/video", &target).unwrap_err();
        server.join().unwrap();
        assert_eq!(fs::read(&target).unwrap(), b"keep");
        assert_eq!(fs::read_dir(&dir).unwrap().count(), 1);
        fs::remove_dir_all(dir).unwrap();
    }
}
