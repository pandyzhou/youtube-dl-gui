"""LumaDL's yt-dlp plugin: sites yt-dlp does not handle well by itself.

- Douyin (抖音): read from the share page, no cookies needed.
- Kuaishou (快手): the desktop page, or the mobile share page when the
  desktop one refuses.
- Xiaohongshu (小红书): video and image notes, xhslink.com short links.
- Image posts (Douyin, Kuaishou, Xiaohongshu, and photo-only posts on
  TikTok, X and Instagram, which yt-dlp skips): lumadl_gallery lists the
  images (and live photo videos), which LumaDL downloads itself.
- bilibili uploader pages (space.bilibili.com/<id>): the upload list, which
  yt-dlp's own extractor often gets refused.
- bilibili: every stream gets all its addresses in url_candidates, official
  CDN nodes first and the slow PCDN nodes last, for LumaDL's
  multi-connection downloader to measure and switch between; the first
  official one becomes the format's url, so plain yt-dlp avoids PCDN too.

Adapted from link-downloader by MoyerZhang-Claude
(https://github.com/MoyerZhang-Claude/link-downloader, app/extractors.py),
licensed under the GNU GPL v3; this file is part of LumaDL, licensed under the
GNU AGPL v3.
"""
import hashlib
import itertools
import re
import struct
import time
import urllib.parse
from urllib.parse import urlparse

from yt_dlp.extractor.common import InfoExtractor
from yt_dlp.utils import (
    ExtractorError,
    determine_ext,
    int_or_none,
    js_to_json,
    parse_duration,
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

GALLERY_FORMAT = 'gallery'


def image_ext(url, default='jpg'):
    """Guesses an image's extension from its address (jpeg is jpg)."""
    m = re.search(r'\.(jpe?g|png|webp|gif|heic|avif)(?:[?#~]|$)', url or '', re.I) or \
        re.search(r'[?&]format=(jpe?g|png|webp|gif)', url or '', re.I)
    ext = m.group(1).lower() if m else default
    return 'jpg' if ext == 'jpeg' else ext


def gallery_info(info, images, music=None):
    """An image post. images: [{'url', 'ext', 'width', 'height', 'alt_urls'?,
    'http_headers'?, 'live'?: {'url', 'ext'}}]; music: an audio format.

    The one placeholder format (the first image) keeps yt-dlp's format
    selection working; its codecs stay unknown, as 'none' would make the
    default selection drop it. The background music is an ordinary audio
    format."""
    images = [dict(img) for img in images if img.get('url')]
    if not images:
        raise ExtractorError('图文作品里没有找到图片', expected=True)
    for img in images:
        img.setdefault('ext', image_ext(img['url']))
    first = images[0]
    placeholder = {'format_id': GALLERY_FORMAT, 'url': first['url'], 'ext': first['ext'], 'format_note': '图文'}
    if first.get('http_headers'):
        placeholder['http_headers'] = first['http_headers']
    out = dict(info)
    music = [m for m in (music if isinstance(music, list) else [music]) if m]
    out.update({'lumadl_gallery': images, 'formats': [placeholder] + music,
                'thumbnail': info.get('thumbnail') or first['url']})
    return out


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
        info = {
            'id': aweme_id,
            'title': ' '.join((item.get('desc') or '').split()) or f'抖音_{aweme_id}',
            'description': item.get('desc'),
            'uploader': traverse_obj(item, ('author', 'nickname')),
            'uploader_id': traverse_obj(item, ('author', ('unique_id', 'short_id')), get_all=False),
            'timestamp': int_or_none(item.get('create_time')),
            'like_count': int_or_none(traverse_obj(item, ('statistics', 'digg_count'))),
            'comment_count': int_or_none(traverse_obj(item, ('statistics', 'comment_count'))),
            'webpage_url': f'https://www.douyin.com/video/{aweme_id}',
        }
        if item.get('images'):
            return gallery_info(info, [img for img in map(self._image, item['images']) if img], self._music(item))
        video = item.get('video') or {}
        info.update({
            'duration': (int_or_none(video.get('duration')) or 0) / 1000 or None,
            'thumbnail': traverse_obj(video, ('cover', 'url_list', 0, {url_or_none})),
            'formats': self._extract_formats(aweme_id, video),
        })
        return info

    def _image(self, img):
        """One image: url_list has webp and jpeg versions of the same size;
        jpeg (opens anywhere) first, the rest as alternatives. A live photo
        brings a short video."""
        urls = [u for u in img.get('url_list') or [] if url_or_none(u)]
        if not urls:
            return None
        jpeg = [u for u in urls if image_ext(u) == 'jpg']
        main = (jpeg or urls)[-1]
        out = {'url': main, 'ext': image_ext(main), 'alt_urls': [u for u in urls if u != main],
               'width': int_or_none(img.get('width')), 'height': int_or_none(img.get('height')),
               'http_headers': self._HEADERS}
        live = traverse_obj(img, ('video', 'play_addr', 'url_list', 0, {url_or_none}))
        if live:
            out['live'] = {'url': live.replace('/playwm/', '/play/'), 'ext': 'mp4'}
        return out

    @staticmethod
    def _music(item):
        """The background music of an image post (silence when it has none)."""
        url = traverse_obj(item, ('music', 'play_url', 'url_list', 0, {url_or_none}))
        if not url:
            return None
        return {'format_id': 'music', 'url': url, 'ext': 'mp3' if '.mp3' in url else 'm4a', 'vcodec': 'none',
                'acodec': 'mp3' if '.mp3' in url else 'aac', 'format_note': '背景音乐',
                'track': traverse_obj(item, ('music', 'title', {str})),
                'duration': int_or_none(traverse_obj(item, ('music', 'duration')))}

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
        caption = ' '.join((photo.get('caption') or '').split())
        meta = {
            'id': photo_id,
            'title': caption or f'快手_{photo_id}',
            'description': caption,
            'uploader': photo.get('userName'),
            'uploader_id': str(photo.get('userId') or '') or None,
            'timestamp': (int_or_none(photo.get('timestamp')) or 0) // 1000 or None,
            'like_count': int_or_none(photo.get('likeCount')),
            'view_count': int_or_none(photo.get('viewCount')),
            'webpage_url': f'https://www.kuaishou.com/short-video/{photo_id}',
        }
        if photo.get('photoType') not in (None, 'VIDEO'):
            return self._atlas(photo, meta)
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
            if self._atlas_data(photo):
                return self._atlas(photo, meta)
            raise ExtractorError('没有找到视频地址', expected=True)
        return {
            **meta,
            'duration': (int_or_none(photo.get('duration')) or 0) / 1000 or None,
            'thumbnail': traverse_obj(photo, ('coverUrls', 0, 'url', {url_or_none})),
            'formats': formats,
        }

    @staticmethod
    def _atlas_data(photo):
        return traverse_obj(photo, (('ext_params', 'extParams', None), 'atlas', {dict}), get_all=False) or {}

    def _atlas(self, photo, meta):
        """An image post: each image is https://<CDN host><path> (atlas.cdn or
        cdnList give the hosts, atlas.list the paths); atlas.music is the path
        of the background music."""
        atlas = self._atlas_data(photo)
        cdns = [c for c in traverse_obj(atlas, (('cdn', ('cdnList', ..., 'cdn')), ...)) if isinstance(c, str)]
        cdns = list(dict.fromkeys(c.strip('/') for c in cdns if c)) or ['p2.a.yximgs.com']
        sizes = atlas.get('size') or []
        images = []
        for i, path in enumerate(atlas.get('list') or []):
            if not isinstance(path, str) or not path:
                continue
            urls = [path] if path.startswith('http') else [f'https://{c}/{path.lstrip("/")}' for c in cdns]
            size = sizes[i] if i < len(sizes) and isinstance(sizes[i], dict) else {}
            images.append({'url': urls[0], 'alt_urls': urls[1:], 'ext': image_ext(urls[0]),
                           'width': int_or_none(size.get('w')), 'height': int_or_none(size.get('h')),
                           'http_headers': self._MOBILE_HEADERS})
        if not images:
            raise ExtractorError('快手图集里没有找到图片', expected=True)
        music = atlas.get('music')
        music_fmt = None
        if isinstance(music, str) and music:
            murl = music if music.startswith('http') else f'https://{cdns[0]}/{music.lstrip("/")}'
            ext = determine_ext(murl, 'm4a')
            music_fmt = {'format_id': 'music', 'url': murl, 'ext': ext, 'vcodec': 'none',
                         'acodec': 'mp3' if ext == 'mp3' else 'aac', 'format_note': '背景音乐',
                         'http_headers': self._MOBILE_HEADERS}
        return gallery_info({**meta, 'thumbnail': traverse_obj(photo, ('coverUrls', 0, 'url', {url_or_none}))},
                            images, music_fmt)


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
        user = note.get('user') or {}
        info = {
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
        }
        if note.get('type') != 'video':
            return gallery_info(info, self._images(note))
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
            **info,
            'formats': formats,
            'thumbnail': traverse_obj(note, ('imageList', 0, ('urlDefault', 'url'), {url_or_none}), get_all=False),
            'duration': int_or_none(traverse_obj(note, ('video', 'capa', 'duration'))),
        }

    def _images(self, note):
        """The images of a note. urlDefault is the compressed one the page
        shows; its image token on sns-img-bd.xhscdn.com is the original, which
        the server converts to a full-size JPEG (often HEIC or PNG
        otherwise). Live photos carry a stream."""
        images = []
        for img in note.get('imageList') or []:
            shown = url_or_none(img.get('urlDefault') or img.get('url')) or \
                traverse_obj(img, ('infoList', ..., 'url', {url_or_none}), get_all=False)
            if not shown:
                continue
            token = '/'.join(shown.split('?')[0].split('/')[5:]).split('!')[0]
            urls = ([f'https://sns-img-bd.xhscdn.com/{token}?imageView2/format/jpg',
                     f'https://ci.xiaohongshu.com/{token}?imageView2/format/jpg',
                     f'https://sns-img-bd.xhscdn.com/{token}'] if token else []) + [shown]
            out = {'url': urls[0], 'alt_urls': urls[1:], 'ext': 'jpg' if token else image_ext(shown, 'webp'),
                   'width': int_or_none(img.get('width')), 'height': int_or_none(img.get('height')),
                   'http_headers': self._HEADERS}
            live = traverse_obj(img, ('stream', ('h264', 'h265'), ..., ('masterUrl', ('backupUrls', ...)),
                                      {url_or_none}), get_all=False)
            if img.get('livePhoto') and live:
                out['live'] = {'url': live, 'ext': 'mp4'}
            images.append(out)
        return images


# ---------------------------------------------------------------- photo posts
#
# yt-dlp takes only the videos: TikTok photo posts give just their music,
# photo-only tweets fail with "No video could be found", photo-only
# Instagram posts with "No video formats found". It has fetched the whole
# post by then; these patches take the photos from the same data. Posts
# with videos keep yt-dlp's result.

def _tiktok_images(aweme):
    """The photos of a TikTok photo post: imagePost.images[].imageURL.urlList
    on the web, image_post_info.images[].display_image.url_list in the app
    API; jpeg first."""
    out = []
    for path, key in ((('imagePost', 'images'), ('imageURL', 'urlList')),
                      (('image_post_info', 'images'), ('display_image', 'url_list'))):
        for img in traverse_obj(aweme, (*path, ..., {dict})) or []:
            urls = [u for u in traverse_obj(img, (*key, ...)) or [] if url_or_none(u)]
            if not urls:
                continue
            urls.sort(key=lambda u: image_ext(u) != 'jpg')
            out.append({'url': urls[0], 'alt_urls': urls[1:], 'ext': image_ext(urls[0]),
                        'width': int_or_none(img.get('imageWidth') or traverse_obj(img, ('display_image', 'width'))),
                        'height': int_or_none(img.get('imageHeight') or traverse_obj(img, ('display_image', 'height')))})
        if out:
            break
    return out


def _patch_tiktok():
    from yt_dlp.extractor import tiktok
    base = tiktok.TikTokBaseIE
    for name in ('_parse_aweme_video_web', '_parse_aweme_video_app'):
        orig = getattr(base, name, None)
        if orig is None or getattr(orig, '_lumadl', False):
            continue

        def make(orig):
            def wrapper(self, aweme_detail, *args, **kwargs):
                info = orig(self, aweme_detail, *args, **kwargs)
                try:
                    flat = kwargs.get('extract_flat') or (len(args) >= 3 and args[2])
                    images = [] if flat else _tiktok_images(aweme_detail)
                    if not images:
                        return info
                    music = [f for f in info.get('formats') or [] if f.get('vcodec') == 'none']
                    fields = {k: v for k, v in info.items() if k not in ('formats', 'thumbnails', 'duration')}
                    fields['title'] = ' '.join((aweme_detail.get('desc') or '').split())[:100] or \
                        f'{fields.get("channel") or fields.get("uploader") or "TikTok"} 的图片'
                    return gallery_info(fields, images, music)
                except Exception:  # noqa: BLE001 - keep yt-dlp's own result
                    return info
            wrapper._lumadl = True
            return wrapper
        setattr(base, name, make(orig))


def _photo_ie():
    from yt_dlp.extractor import tiktok

    class LumaTikTokPhotoIE(tiktok.TikTokIE):
        """TikTok photo links (tiktok.com/@user/photo/<id>): yt-dlp only
        takes /video/. The data is the same as a video's."""
        IE_NAME = 'tiktok:photo'
        _VALID_URL = r'https?://www\.tiktokv?\.com/@(?P<user_id>[\w\.-]+)?/photo/(?P<id>\d+)'
        _TESTS = []

        @staticmethod
        def _create_url(user_id, video_id):
            return f'https://www.tiktok.com/@{user_id or "_"}/photo/{video_id}'

    return LumaTikTokPhotoIE


def _tweet_photos(status):
    """The photos of a tweet (or of the tweet it quotes). The original size
    is ?format=jpg&name=orig."""
    for st in (status or {}, (status or {}).get('quoted_status') or {}):
        media = traverse_obj(st, ('extended_entities', 'media', lambda _, m: m['type'] == 'photo', {dict})) or []
        photos = []
        for m in media:
            src = url_or_none(m.get('media_url_https') or m.get('media_url'))
            if not src:
                continue
            ext = image_ext(src)
            base = re.sub(r'\.\w+$', '', src.split('?')[0])
            orig = traverse_obj(m, ('original_info', {dict})) or {}
            photos.append({'url': f'{base}?format={ext}&name=orig', 'ext': ext,
                           'alt_urls': [f'{base}?format={ext}&name=4096x4096', f'{base}?format={ext}&name=large'],
                           'width': int_or_none(orig.get('width')), 'height': int_or_none(orig.get('height'))})
        if photos:
            return photos
    return []


def _tweet_has_video(status):
    media = traverse_obj(status, ((None, 'quoted_status'), 'extended_entities', 'media', ..., 'type')) or []
    return any(t != 'photo' for t in media) or bool((status or {}).get('card'))


def _patch_twitter():
    from yt_dlp.extractor import twitter as tw
    from yt_dlp.utils import unified_timestamp
    ie_cls = tw.TwitterIE
    if getattr(ie_cls._real_extract, '_lumadl', False):
        return
    orig_status, orig_extract = ie_cls._extract_status, ie_cls._real_extract

    def _extract_status(self, twid):
        # Fetched once per extraction: looked at here, then used by yt-dlp.
        cache = self.__dict__.setdefault('_lumadl_status', {})
        if twid not in cache:
            cache[twid] = orig_status(self, twid)
        return cache[twid]

    def _real_extract(self, url):
        self._lumadl_status = {}
        try:
            twid = self._match_valid_url(url).group('id')
            status = self._extract_status(twid)
            photos = _tweet_photos(status)
        except Exception:  # noqa: BLE001 - yt-dlp reports its own errors
            return orig_extract(self, url)
        if not photos or _tweet_has_video(status):
            return orig_extract(self, url)
        user = status.get('user') or {}
        text = traverse_obj(status, (('full_text', 'text'), {str}), get_all=False) or ''
        text = re.sub(r'\s*https?://t\.co/\S+', '', text).strip()  # the trailing t.co link is the photo itself
        sn = user.get('screen_name')
        return gallery_info({
            'id': twid, 'title': ' '.join(text.split())[:100] or f'{user.get("name") or "X"} 的图片',
            'description': text, 'uploader': user.get('name'), 'uploader_id': sn,
            'timestamp': unified_timestamp(status.get('created_at')),
            'like_count': int_or_none(status.get('favorite_count')),
            'repost_count': int_or_none(status.get('retweet_count')),
            'age_limit': 18 if status.get('possibly_sensitive') else 0,
            'webpage_url': f'https://x.com/{sn or "i/web"}/status/{twid}',
        }, photos)

    _real_extract._lumadl = True
    ie_cls._extract_status = _extract_status
    ie_cls._real_extract = _real_extract


def _ig_image(media):
    cand = traverse_obj(media, ('image_versions2', 'candidates', lambda _, v: url_or_none(v['url']), {dict})) or []
    if not cand:
        return None
    best = max(cand, key=lambda c: (c.get('width') or 0) * (c.get('height') or 0))
    return {'url': best['url'], 'ext': image_ext(best['url']),
            'width': int_or_none(best.get('width')), 'height': int_or_none(best.get('height')),
            'alt_urls': [c['url'] for c in cand if c is not best][:2],
            'http_headers': {'Referer': 'https://www.instagram.com/'}}


def _patch_instagram():
    from yt_dlp.extractor import instagram as ig
    base = ig.InstagramBaseIE
    orig = base._extract_product
    if getattr(orig, '_lumadl', False):
        return

    def _extract_product(self, product_info, video_id=None, get_comments=True):
        info = orig(self, product_info, video_id, get_comments)
        try:
            prod = product_info[0] if isinstance(product_info, list) else product_info
            items = traverse_obj(prod, ('carousel_media', ..., {dict})) or [prod]
            if any(m.get('video_versions') or m.get('media_type') == 2 for m in items):
                return info  # videos: yt-dlp's result
            images = [x for x in (_ig_image(m) for m in items) if x]
            if not images:
                return info
            fields = {k: v for k, v in info.items() if k not in ('_type', 'entries', 'formats', 'thumbnails',
                                                                  'duration', '__post_extractor')}
            fields['title'] = (traverse_obj(prod, ('caption', 'text', {str})) or '').strip()[:100] or \
                f'{fields.get("channel") or "Instagram"} 的图片'
            return gallery_info(fields, images)
        except Exception:  # noqa: BLE001 - keep yt-dlp's own result
            return info

    _extract_product._lumadl = True
    base._extract_product = _extract_product


for _patch in (_patch_tiktok, _patch_twitter, _patch_instagram):
    try:
        _patch()
    except Exception:  # noqa: BLE001 - a changed yt-dlp only loses the photos
        pass

try:
    LumaTikTokPhotoIE = _photo_ie()
except Exception:  # noqa: BLE001
    pass

# ---------------------------------------------------------------- bilibili uploader pages
#
# yt-dlp's BilibiliSpaceVideo is often refused (HTTP 412 / code -352): the
# upload list wants a WBI signature and some browser fingerprint fields.
# This lists an uploader's videos with them, and falls back to an unsigned
# list of all their uploads when the signed one is refused anyway.

_MIXIN_TAB = [46, 47, 18, 2, 53, 8, 23, 32, 15, 50, 10, 31, 58, 3, 45, 35, 27, 43, 5, 49, 33, 9, 42, 19, 29, 28, 14,
              39, 12, 38, 41, 13, 37, 48, 7, 16, 24, 55, 40, 61, 26, 17, 0, 1, 60, 51, 30, 4, 22, 25, 54, 21, 56, 59, 6,
              63, 57, 62, 11, 36, 20, 34, 44, 52]
_DM = {'dm_img_list': '[]', 'dm_img_str': 'V2ViR0wgMS4wIChPcGVuR0wgRVMgMi4wIENocm9taXVtKQ',
       'dm_cover_img_str': 'QU5HTEUgKEludGVsLCBJbnRlbChSKSBVSEQgR3JhcGhpY3MgNjIwIERpcmVjdDNEMTEgdnNfNV8wIHBzXzVfMCwgRDN'
                           'EMTEpR29vZ2xlIEluYy4gKEludGVsKQ'}
_BILI_API = 'https://api.bilibili.com'
_MAX_ENTRIES = 1000


class LumaBiliSpaceIE(InfoExtractor):
    IE_NAME = 'bilibili:space:uploads'
    IE_DESC = 'B站 UP 主的投稿视频'
    _VALID_URL = r'https?://space\.bilibili\.com/(?P<id>\d+)(?:/(?:video|upload/video|upload))?/?(?:[?#]|$)'

    def _headers(self, mid):
        return {'Referer': f'https://space.bilibili.com/{mid}/upload/video', 'Origin': 'https://space.bilibili.com',
                'User-Agent': DESKTOP_UA}

    def _wbi_key(self, mid):
        nav = self._download_json(f'{_BILI_API}/x/web-interface/nav', mid, '获取签名参数', fatal=False,
                                  headers=self._headers(mid)) or {}
        img = traverse_obj(nav, ('data', 'wbi_img', {dict})) or {}
        lookup = ''.join(u.rpartition('/')[2].partition('.')[0] for u in (img.get('img_url', ''), img.get('sub_url', '')))
        if len(lookup) < 64:
            return None
        return ''.join(lookup[i] for i in _MIXIN_TAB)[:32]

    @staticmethod
    def _sign(params, key):
        p = dict(params, wts=round(time.time()))
        p = {k: ''.join(ch for ch in str(v) if ch not in "!'()*") for k, v in sorted(p.items())}
        p['w_rid'] = hashlib.md5((urllib.parse.urlencode(p) + key).encode()).hexdigest()
        return p

    def _entry(self, bvid, title, duration):
        return self.url_result(f'https://www.bilibili.com/video/{bvid}', 'BiliBili', bvid, title, duration=duration)

    def _signed_list(self, mid):
        key = self._wbi_key(mid)
        if not key:
            return None, None
        entries, name = [], None
        for pn in itertools.count(1):
            params = {'mid': mid, 'ps': 50, 'pn': pn, 'order': 'pubdate', 'platform': 'web', **_DM}
            data = None
            for attempt in range(3):  # rate limited (412 / -412): wait and try again
                if pn > 1 or attempt:
                    time.sleep(1 + 3 * attempt)
                data = self._download_json(f'{_BILI_API}/x/space/wbi/arc/search', mid, f'读取投稿列表第 {pn} 页',
                                           query=self._sign(params, key), headers=self._headers(mid), fatal=False)
                if data and data.get('code') not in (-412, -352):
                    break
            if not data or data.get('code') != 0:
                if not entries:
                    return None, None
                self.report_warning(f'B站暂时限制了访问，只读到了前 {len(entries)} 个视频；过一会儿再解析可以读到更多')
                return entries, name
            vlist = traverse_obj(data, ('data', 'list', 'vlist', {list})) or []
            for v in vlist:
                if v.get('bvid'):
                    name = name or v.get('author')
                    entries.append(self._entry(v['bvid'], v.get('title'), parse_duration(v.get('length'))))
            total = traverse_obj(data, ('data', 'page', 'count', {int})) or 0
            if not vlist or len(entries) >= total or len(entries) >= _MAX_ENTRIES:
                return entries, name

    def _unsigned_list(self, mid):
        entries = []
        for pn in itertools.count(1):
            if pn > 1:
                time.sleep(1)
            data = self._download_json(f'{_BILI_API}/x/series/recArchivesByKeywords', mid, f'读取投稿列表第 {pn} 页',
                                       query={'mid': mid, 'keywords': '', 'ps': 100, 'pn': pn},
                                       headers=self._headers(mid))
            if data.get('code') != 0:
                raise ExtractorError(f'B站返回错误 {data.get("code")}：{data.get("message") or ""}', expected=True)
            arcs = traverse_obj(data, ('data', 'archives', {list})) or []
            for a in arcs:
                if a.get('bvid'):
                    entries.append(self._entry(a['bvid'], a.get('title'), int_or_none(a.get('duration'))))
            total = traverse_obj(data, ('data', 'page', 'total', {int})) or 0
            if not arcs or len(entries) >= total or len(entries) >= _MAX_ENTRIES:
                return entries

    def _visitor_cookies(self, mid):
        """The buvid3 / buvid4 cookies a browser gets on its first visit;
        without them the list endpoints answer 412."""
        if self._get_cookies('https://api.bilibili.com').get('buvid3'):
            return
        spi = self._download_json(f'{_BILI_API}/x/frontend/finger/spi', mid, '获取访客标识', fatal=False,
                                  headers=self._headers(mid)) or {}
        for name, key in (('buvid3', 'b_3'), ('buvid4', 'b_4')):
            value = traverse_obj(spi, ('data', key, {str}))
            if value:
                self._set_cookie('.bilibili.com', name, value)

    def _real_extract(self, url):
        mid = self._match_id(url)
        self._visitor_cookies(mid)
        entries, name = self._signed_list(mid)
        if entries is None:
            self.report_warning('B站拦截了投稿列表接口，改用另一个接口（会包含直播回放）')
            entries = self._unsigned_list(mid)
        if not name:
            card = self._download_json(f'{_BILI_API}/x/web-interface/card', mid, '读取 UP 主信息', fatal=False,
                                       query={'mid': mid}, headers=self._headers(mid)) or {}
            name = traverse_obj(card, ('data', 'card', 'name', {str}))
        title = f'{name} 的投稿视频' if name else f'UP 主 {mid} 的投稿视频'
        return self.playlist_result(entries, mid, title, uploader=name, uploader_id=mid)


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
