import test from "node:test";
import assert from "node:assert/strict";
import { outputTarget, renderSongFilename, validDirName, validFilename } from "../naming.js";

const rip = {
  adam_id: "123",
  title: "A/B: Song?",
  album_name: "Album.",
  artist_name: "Artist",
  codec: "alac",
  language: "ja",
  url: "https://music.apple.com/jp/song/x/123",
  storefront: "jp",
  is_music_video: false,
  force: false,
};

test("renderSongFilename matches the upstream default shape", () => {
  assert.equal(renderSongFilename(rip, 7), "1-07 AB Song.m4a");
  assert.equal(renderSongFilename({ ...rip, title: "" }, 0), "1-01 123.m4a");
});

test("filename sanitising removes Windows-forbidden characters and trailing dots", () => {
  assert.equal(validFilename("<>:\"/\\|?*x"), "x");
  assert.equal(validDirName("album..."), "album");
});

test("outputTarget uses catalog disc and track metadata when present", () => {
  const target = outputTarget("/library", rip, {
    id: "123",
    name: "Title",
    artistName: "Artist",
    albumName: "Album",
    genreNames: [],
    hasLyrics: false,
    appleDigitalMaster: false,
    hiResLossless: false,
    audioTraits: [],
    discNumber: 2,
    trackNumber: 3,
    albumArtist: "Album Artist",
  });
  assert.equal(target.filePath, "/library/Album Artist/Album/2-03 Title.m4a");
});
