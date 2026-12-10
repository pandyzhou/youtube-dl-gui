"""LumaDL's yt-dlp plugin: sites yt-dlp does not handle well by itself.

- Douyin (抖音): read from the share page, no cookies needed.
- Kuaishou (快手): the desktop page, or the mobile share page when the
  desktop one refuses.
- Xiaohongshu (小红书): video notes and xhslink.com short links.
- bilibili: every stream gets all its addresses in url_candidates, official
  CDN nodes first and the slow PCDN nodes last, for LumaDL's
  multi-connection downloader to measure and switch between; the first
  official one becomes the format's url, so plain yt-dlp avoids PCDN too.

Image posts are reported as such: LumaDL downloads videos only.

Adapted from link-downloader by MoyerZhang-Claude
(https://github.com/MoyerZhang-Claude/link-downloader, app/extractors.py),
licensed under the GNU GPL v3; this file is part of LumaDL, licensed under the
GNU AGPL v3.
"""
import re
import struct
from urllib.parse import urlparse

from yt_dlp.extractor.common import InfoExtractor
from yt_dlp.utils import (
    ExtractorError,
    int_or_none,
    js_to_json,
    traverse_obj,
    url_or_none,
)

MOBILE_UA = ('Mozilla/5.0 (iPhone; CPU iPhone OS 16_6 like Mac OS X) AppleWebKit/605.1.15 '
             '(KHTML, like Gecko) Version/16.6 Mobile/15E148 Safari/604.1')
ANDROID_UA = ('Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 '
              '(KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36')
DESKTOP_UA = ('Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 '
              '(KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36')

_CODEC_NAMES = {b'avc1': 'h264', b'avc3': 'h264', b'hvc1': 'h265', b'hev1': 'h265',
                b'av01': 'av1', b'vp09': 'vp9'}

IMAGE_POST = '这是图文作品，流光下载目前只能下载视频'


def probe_mp4_header(data):
    """The width, height and codec of the video track, read from the first
    bytes of an MP4 (when its moov box comes first)."""
    width = height = codec = None
    pos = 0
    while True:
        pos = data.find(b'tkhd', pos)
        if pos < 4 or pos + 92 > len(data):
            break
        base = pos - 4
        version = data[base + 8]
        off = base + 8 + 4 + (32 if version == 1 else 20) + 16
        if off + 44 > len(data):
            break
        matrix_a, matrix_b = struct.unpack('>ii', data[off:off + 8])
        w, h = struct.unpack('>II', data[off + 36:off + 44])
        w, h = w >> 16, h >> 16
        if w and h:
            if matrix_a == 0 and matrix_b != 0:  # rotated by 90 or 270 degrees
                w, h = h, w
            width, height = w, h
            break
        pos += 4
    pos = 0
    while True:
        pos = data.find(b'stsd', pos)
        if pos < 4 or pos + 20 > len(data):
            break
        codec = _CODEC_NAMES.get(data[pos + 16:pos + 20])
        if codec:
            break
        pos += 4
    return width, height, codec


class LumaDouyinShareIE(InfoExtractor):
    IE_NAME = 'douyin:share'
    IE_DESC = '抖音（分享页解析，免 cookies）'
    _VALID_URL = r'''(?x)https?://(?:
        v\.douyin\.com/[\w-]+|
        (?:www\.|m\.)?(?:ies)?douyin\.com/(?:share/)?(?:video|note|slides)/\d+|
        (?:www\.)?douyin\.com/[^?#]*\?(?:[^#]*&)?modal_id=\d+
    )'''
    _HEADERS = {'User-Agent': MOBILE_UA, 'Referer': 'https://www.douyin.com/'}
    # Probed from low to high; ratio=default is the file the author uploaded.
    _RATIOS = ('540p', '720p', '1080p', 'default')

    def _real_extract(self, url):
        aweme_id = self._search_regex(
            (r'/(?:video|note|slides)/(\d+)', r'[?&]modal_id=(\d+)'), url, 'id', default=None)
        if not aweme_id:
            urlh = self._request_webpage(url, None, '解析短链接', headers=self._HEADERS)
            aweme_id = self._search_regex(
                (r'/(?:video|note|slides)/(\d+)', r'[?&]modal_id=(\d+)'), urlh.url, 'id')

        item = self._fetch_item(aweme_id)
        if item.get('images'):
            raise ExtractorError(IMAGE_POST, expected=True)
        video = item.get('video') or {}
        return {
            'id': aweme_id,
            'title': ' '.join((item.get('desc') or '').split()) or f'抖音_{aweme_id}',
            'description': item.get('desc'),
            'uploader': traverse_obj(item, ('author', 'nickname')),
            'uploader_id': traverse_obj(item, ('author', ('unique_id', 'short_id')), get_all=False),
            'timestamp': int_or_none(item.get('create_time')),
            'like_count': int_or_none(traverse_obj(item, ('statistics', 'digg_count'))),
            'comment_count': int_or_none(traverse_obj(item, ('statistics', 'comment_count'))),
            'webpage_url': f'https://www.douyin.com/video/{aweme_id}',
            'duration': (int_or_none(video.get('duration')) or 0) / 1000 or None,
            'thumbnail': traverse_obj(video, ('cover', 'url_list', 0, {url_or_none})),
            'formats': self._extract_formats(aweme_id, video),
        }

    def _fetch_item(self, aweme_id):
        page_url = f'https://www.iesdouyin.com/share/video/{aweme_id}/'
        # The share page's anti-bot script sets gfkadpd and relies on the ttwid the server sends.
        self._set_cookie('.iesdouyin.com', 'gfkadpd', '1243,16720')
        last_res = None
        for attempt in range(3):
            webpage = self._download_webpage(
                page_url, aweme_id, f'下载分享页 ({attempt + 1})', headers=self._HEADERS)
            data = self._search_json(
                r'window\._ROUTER_DATA\s*=', webpage, 'router data', aweme_id, default={})
            res = traverse_obj(data, ('loaderData', ..., 'videoInfoRes', {dict}), get_all=False)
            if res:
                last_res = res
                item = traverse_obj(res, ('item_list', 0, {dict}))
                if item:
                    return item
                break
        reason = traverse_obj(last_res, ('filter_list', 0, ('detail_msg', 'filter_reason')), get_all=False)
        raise ExtractorError(f'抖音没有返回作品数据{"：" + reason if reason else "（可能已删除或设为私密）"}',
                             expected=True)

    def _extract_formats(self, aweme_id, video):
        uri = traverse_obj(video, ('play_addr', 'uri'))
        src_w, src_h = int_or_none(video.get('width')), int_or_none(video.get('height'))
        if not uri:
            play = traverse_obj(video, ('play_addr', 'url_list', 0, {url_or_none}))
            if not play:
                raise ExtractorError('没有找到视频地址', expected=True)
            return [{'url': play.replace('/playwm/', '/play/'), 'format_id': 'default', 'ext': 'mp4',
                     'width': src_w, 'height': src_h, 'http_headers': self._HEADERS}]

        formats, seen_sizes = [], {}
        for ratio in self._RATIOS:
            play_url = f'https://aweme.snssdk.com/aweme/v1/play/?video_id={uri}&ratio={ratio}&line=0'
            urlh = self._request_webpage(
                play_url, aweme_id, f'探测清晰度 {ratio}', fatal=False,
                headers={**self._HEADERS, 'Range': 'bytes=0-65535'})
            if not urlh:
                continue
            size = int_or_none(self._search_regex(
                r'/(\d+)$', urlh.headers.get('Content-Range') or '', 'size', default=None))
            width, height, vcodec = probe_mp4_header(urlh.read())
            if size and size in seen_sizes:
                # The same file: the server falls back to another ratio when one is missing.
                if ratio == 'default':
                    seen_sizes[size]['format_note'] = '原画'
                    seen_sizes[size]['format_id'] = 'original'
                continue
            if ratio == 'default' and not (width and height):
                width, height = src_w, src_h
            fmt = {
                'url': play_url,
                'format_id': 'original' if ratio == 'default' else ratio,
                'format_note': '原画' if ratio == 'default' else None,
                'ext': 'mp4',
                'width': width,
                'height': height,
                'vcodec': vcodec,
                'acodec': 'aac',
                'filesize': size,
                'http_headers': self._HEADERS,
            }
            formats.append(fmt)
            if size:
                seen_sizes[size] = fmt
        if not formats:
            raise ExtractorError('无法获取视频地址', expected=True)
        for f in formats:
            f['quality'] = min(f['width'], f['height']) if f.get('width') and f.get('height') else 0
        return formats


class LumaKuaishouShareIE(InfoExtractor):
    IE_NAME = 'kuaishou:share'
    IE_DESC = '快手'
    _VALID_URL = r'''(?x)https?://(?:
        (?:v\.kuaishou\.com|v\.kuaishouapp\.com)/[\w-]+|
        (?:www\.)?kuaishou\.com/(?:f/[\w-]+|short-video/\w+)|
        (?:v\.m\.chenzhongtech\.com|m\.gifshow\.com|c\.kuaishou\.com|v\.m\.kuaishou\.com)/fw/photo/\w+
    )'''
    _HEADERS = {'User-Agent': DESKTOP_UA, 'Referer': 'https://www.kuaishou.com/'}
    _MOBILE_HEADERS = {'User-Agent': ANDROID_UA, 'Referer': 'https://m.gifshow.com/'}

    def _real_extract(self, url):
        page_url = url
        if '/short-video/' not in url:
            urlh = self._request_webpage(url, None, '解析短链接', headers=self._HEADERS)
            page_url = urlh.url
        photo_id = self._search_regex(
            (r'/short-video/(\w+)', r'/photo/(\w+)', r'[?&]photoId=(\w+)'), page_url, 'photo id')
        if '/short-video/' not in page_url:
            page_url = f'https://www.kuaishou.com/short-video/{photo_id}'

        webpage = self._download_webpage(page_url, photo_id, '下载视频页', headers=self._HEADERS, fatal=False) or ''
        state = self._search_json(
            r'window\.__APOLLO_STATE__\s*=', webpage, 'apollo state', photo_id, default={})
        client = state.get('defaultClient') or {}
        photo = client.get(f'VisionVideoDetailPhoto:{photo_id}') or next(
            (v for k, v in client.items() if k.startswith('VisionVideoDetailPhoto:')), None)
        if not photo:
            # The desktop page often refuses (it only returns {"result":2}); the mobile share page has it all.
            return self._from_mobile(photo_id)

        formats = []
        resources = traverse_obj(photo, ('videoResource', 'json', {dict})) or {}
        for codec_key, vcodec in (('h264', 'h264'), ('hevc', 'h265')):
            for rep in traverse_obj(resources, (codec_key, 'adaptationSet', ..., 'representation', ...)):
                rep_url = url_or_none(rep.get('url'))
                if not rep_url:
                    continue
                formats.append({
                    'url': rep_url,
                    'format_id': f'{codec_key}-{rep.get("qualityType") or rep.get("id")}',
                    'format_note': rep.get('qualityLabel'),
                    'ext': 'mp4',
                    'width': int_or_none(rep.get('width')),
                    'height': int_or_none(rep.get('height')),
                    'fps': int_or_none(rep.get('frameRate')),
                    'tbr': int_or_none(rep.get('avgBitrate')),
                    'filesize': int_or_none(rep.get('fileSize')),
                    'vcodec': vcodec,
                    'acodec': 'aac',
                    'http_headers': self._HEADERS,
                })
        if not formats:
            for key, vcodec in (('photoUrl', 'h264'), ('photoH265Url', 'h265')):
                u = url_or_none(photo.get(key))
                if u:
                    formats.append({'url': u, 'format_id': key, 'ext': 'mp4', 'vcodec': vcodec,
                                    'acodec': 'aac', 'http_headers': self._HEADERS})
        if not formats:
            # No video address: most likely an image post, which only the mobile page describes.
            return self._from_mobile(photo_id)

        author = next((v for k, v in client.items() if k.startswith('VisionVideoDetailAuthor:')), {})
        caption = ' '.join((photo.get('caption') or '').split())
        return {
            'id': photo_id,
            'title': caption or f'快手_{photo_id}',
            'description': caption,
            'uploader': author.get('name'),
            'uploader_id': author.get('id'),
            'duration': (int_or_none(photo.get('duration')) or 0) / 1000 or None,
            'timestamp': (int_or_none(photo.get('timestamp')) or 0) // 1000 or None,
            'thumbnail': url_or_none(photo.get('coverUrl')),
            'like_count': int_or_none(photo.get('realLikeCount')),
            'webpage_url': f'https://www.kuaishou.com/short-video/{photo_id}',
            'formats': formats,
        }

    def _from_mobile(self, photo_id):
        webpage = self._download_webpage(f'https://m.gifshow.com/fw/photo/{photo_id}', photo_id,
                                         '下载手机分享页', headers=self._MOBILE_HEADERS)
        state = self._search_json(r'window\.INIT_STATE\s*=', webpage, 'init state', photo_id, default={})
        photo = next((v['photo'] for v in state.values() if isinstance(v, dict)
                      and isinstance(v.get('photo'), dict) and v['photo'].get('photoId')), None)
        if not photo:
            if 'captcha' in webpage.lower():
                raise ExtractorError('快手要求人机验证，请稍后重试', expected=True)
            raise ExtractorError('快手没有返回视频数据（可能已删除或设为私密）', expected=True)
        if photo.get('photoType') not in (None, 'VIDEO'):
            raise ExtractorError(IMAGE_POST, expected=True)
        formats = []
        for rep in traverse_obj(photo, ('manifest', 'adaptationSet', ..., 'representation', ...)):
            rep_url = url_or_none(rep.get('url'))
            if not rep_url:
                continue
            codec = {'avc': 'h264', 'hevc': 'h265'}.get(rep.get('videoCodec'), rep.get('videoCodec'))
            formats.append({
                'url': rep_url,
                'format_id': f'{rep.get("videoCodec") or "v"}-{rep.get("qualityType") or rep.get("id")}',
                'format_note': rep.get('qualityLabel'),
                'ext': 'mp4',
                'width': int_or_none(rep.get('width')),
                'height': int_or_none(rep.get('height')),
                'fps': int_or_none(rep.get('frameRate')),
                'tbr': int_or_none(rep.get('avgBitrate')),
                'filesize': int_or_none(rep.get('fileSize')),
                'vcodec': codec,
                'acodec': 'aac',
                'http_headers': self._MOBILE_HEADERS,
            })
        if not formats:
            u = traverse_obj(photo, ('mainMvUrls', 0, 'url', {url_or_none}))
            if u:
                formats.append({'url': u, 'format_id': 'main', 'ext': 'mp4', 'width': int_or_none(photo.get('width')),
                                'height': int_or_none(photo.get('height')), 'acodec': 'aac',
                                'http_headers': self._MOBILE_HEADERS})
        if not formats:
            if traverse_obj(photo, (('ext_params', 'extParams', None), 'atlas', {dict}), get_all=False):
                raise ExtractorError(IMAGE_POST, expected=True)
            raise ExtractorError('没有找到视频地址', expected=True)
        caption = ' '.join((photo.get('caption') or '').split())
        return {
            'id': photo_id,
            'title': caption or f'快手_{photo_id}',
            'description': caption,
            'uploader': photo.get('userName'),
            'uploader_id': str(photo.get('userId') or '') or None,
            'timestamp': (int_or_none(photo.get('timestamp')) or 0) // 1000 or None,
            'like_count': int_or_none(photo.get('likeCount')),
            'view_count': int_or_none(photo.get('viewCount')),
            'webpage_url': f'https://www.kuaishou.com/short-video/{photo_id}',
            'duration': (int_or_none(photo.get('duration')) or 0) / 1000 or None,
            'thumbnail': traverse_obj(photo, ('coverUrls', 0, 'url', {url_or_none})),
            'formats': formats,
        }


class LumaXiaoHongShuNoteIE(InfoExtractor):
    """Xiaohongshu notes, including xhslink.com short links. The note is in
    window.__INITIAL_STATE__ → note.noteDetailMap[id].note; type 'video' is a
    video note. The web page wants the xsec_token the share link carries."""
    IE_NAME = 'xiaohongshu:note'
    IE_DESC = '小红书'
    _VALID_URL = r'''(?x)https?://(?:
        (?:www\.)?xhslink\.com/(?:[a-z]/)?[\w-]+|
        (?:www\.)?(?:xiaohongshu|rednote)\.com/(?:explore|discovery/item|user/profile/[\da-f]+)/(?P<id>[\da-f]{24})
    )'''
    _HEADERS = {'User-Agent': DESKTOP_UA, 'Referer': 'https://www.xiaohongshu.com/'}

    def _real_extract(self, url):
        note_id = self._match_valid_url(url).group('id')
        if not note_id:
            urlh = self._request_webpage(url, None, '解析短链接', headers=self._HEADERS)
            url = urlh.url
            note_id = self._search_regex(r'/(?:explore|discovery/item|user/profile/[\da-f]+)/([\da-f]{24})',
                                         url, 'note id')
        webpage = self._download_webpage(url, note_id, '下载笔记页', headers=self._HEADERS)
        state = self._search_json(r'window\.__INITIAL_STATE__\s*=', webpage, 'initial state', note_id,
                                  transform_source=js_to_json, default={})
        note = traverse_obj(state, ('note', 'noteDetailMap', note_id, 'note', {dict})) or \
            traverse_obj(state, ('note', 'noteDetailMap', ..., 'note', {dict}), get_all=False) or {}
        if not note:
            if '/login' in url or 'login' in (self._og_search_title(webpage, default='') or '').lower():
                self.raise_login_required('小红书要求登录后才能看这篇笔记')
            raise ExtractorError('小红书没有返回笔记内容：链接要带分享时的 xsec_token（从 App 或网页的「分享」复制完整链接），'
                                 '或者笔记已删除', expected=True)
        if note.get('type') != 'video':
            raise ExtractorError(IMAGE_POST, expected=True)
        user = note.get('user') or {}
        formats = []
        for codec, streams in (traverse_obj(note, ('video', 'media', 'stream', {dict})) or {}).items():
            for st in streams or []:
                urls = [u for u in [st.get('masterUrl'), *(st.get('backupUrls') or [])] if url_or_none(u)]
                if not urls:
                    continue
                fmt = {
                    'url': urls[0],
                    'format_id': f'{codec}-{st.get("qualityType") or st.get("streamType") or len(formats)}',
                    'ext': 'mp4', 'width': int_or_none(st.get('width')), 'height': int_or_none(st.get('height')),
                    'fps': int_or_none(st.get('fps')), 'vcodec': st.get('videoCodec') or codec,
                    'acodec': st.get('audioCodec'), 'tbr': int_or_none(st.get('avgBitrate'), 1000),
                    'filesize': int_or_none(st.get('size')), 'http_headers': self._HEADERS,
                }
                if len(urls) > 1:
                    fmt['url_candidates'] = urls
                formats.append(fmt)
        if not formats:
            raise ExtractorError('小红书视频笔记里没有找到视频地址', expected=True)
        return {
            'id': note_id,
            'title': ' '.join((note.get('title') or note.get('desc') or '').split())[:100] or f'小红书_{note_id}',
            'description': note.get('desc'),
            'uploader': user.get('nickname') or user.get('nickName'),
            'uploader_id': user.get('userId'),
            'timestamp': (int_or_none(note.get('time')) or 0) // 1000 or None,
            'like_count': int_or_none(traverse_obj(note, ('interactInfo', 'likedCount'))),
            'comment_count': int_or_none(traverse_obj(note, ('interactInfo', 'commentCount'))),
            'tags': traverse_obj(note, ('tagList', ..., 'name', {str})),
            'webpage_url': url,
            'formats': formats,
            'thumbnail': traverse_obj(note, ('imageList', 0, ('urlDefault', 'url'), {url_or_none}), get_all=False),
            'duration': int_or_none(traverse_obj(note, ('video', 'capa', 'duration'))),
        }


# bilibili gives each stream a main address and a few backups. The main one
# is mostly a PCDN node (other people's home lines, such as
# xy*.mcdn.bilivideo.cn:8082 or *.mountaintoys.cn:4483) that can drop to a
# few dozen KB/s; the official CDN nodes among the backups
# (upos-sz-*.bilivideo.com, cn-*.bilivideo.com) are usually far faster.

_PCDN_HOST = re.compile(r'\.mcdn\.bilivideo\.(?:cn|com)$|\.szbdyd\.com$|mountaintoys\.cn$')
# An upos address works on these official mirrors as well (the signature is
# not bound to the host), which gives the speed test more choice.
_BILI_MIRRORS = ('upos-sz-mirrorali.bilivideo.com', 'upos-sz-mirrorhw.bilivideo.com',
                 'upos-sz-mirrorcos.bilivideo.com')


def _is_pcdn(url):
    p = urlparse(url)
    return bool(_PCDN_HOST.search(p.hostname or '')) or p.port not in (None, 80, 443)


def bili_url_candidates(base, backups):
    """Official nodes (bilibili's backups, then the mirrors) first, PCDN last."""
    urls = [u for u in [base, *backups] if u]
    official = [u for u in urls if not _is_pcdn(u)]
    pcdn = [u for u in urls if _is_pcdn(u)]
    src = next((u for u in urls if urlparse(u).path.startswith('/upgcxcode/')), None)
    mirrors = []
    if src:
        p = urlparse(src)
        mirrors = [p._replace(scheme='https', netloc=h).geturl() for h in _BILI_MIRRORS]
    return list(dict.fromkeys(official + mirrors + pcdn))


def _patch_bilibili():
    from yt_dlp.extractor import bilibili as bili
    base = getattr(bili, 'BilibiliBaseIE', None)
    orig = getattr(base, 'extract_formats', None)
    if orig is None or getattr(orig, '_lumadl', False):
        return

    def extract_formats(self, play_info):
        formats = orig(self, play_info)
        try:
            backups = {}
            streams = list(traverse_obj(play_info, ('dash', (None, 'dolby'), ('video', 'audio'), ..., {dict})) or [])
            flac = traverse_obj(play_info, ('dash', 'flac', 'audio', {dict}))
            if flac:
                streams.append(flac)
            for s in streams:
                base_url = traverse_obj(s, 'baseUrl', 'base_url', 'url')
                if base_url:
                    backups[base_url] = list(traverse_obj(s, 'backupUrl', 'backup_url', default=None) or [])
            for d in play_info.get('durl') or []:
                if d.get('url'):
                    backups[d['url']] = list(d.get('backup_url') or [])
            for f in formats:
                if f.get('url') in backups and not f.get('fragments'):
                    cands = bili_url_candidates(f['url'], backups[f['url']])
                    if len(cands) > 1:
                        f['url_candidates'] = cands
                        f['url'] = cands[0]
        except Exception:  # noqa: BLE001 - never break bilibili itself
            pass
        return formats

    extract_formats._lumadl = True
    base.extract_formats = extract_formats


try:
    _patch_bilibili()
except Exception:  # noqa: BLE001 - a changed yt-dlp only loses the address list
    pass
