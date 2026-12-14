import { personalDocumentSourceLabel } from '../i18n/personalDocumentPresentation'

/** A source appears once in the summary, independently of the ingestion actor. */
export function knowledgeSourceLabel(item: { channel?: string; type?: string }, t: (key: string) => string, locale: string) {
  if (item.channel === 'feishu_personal') return personalDocumentSourceLabel(locale)
  const sources: Record<string, string> = {
    feishu: 'channelFeishu', feishu_drive: 'channelFeishuDrive', lark_drive: 'channelLarkDrive',
    notion: 'channelNotion', yuque: 'channelYuque', confluence: 'channelConfluence', gitlab: 'channelGitLab',
    ima: 'channelIma', wechat: 'channelWechat', wecom: 'channelWecom', dingtalk: 'channelDingtalk',
    slack: 'channelSlack', im: 'channelIm', api: 'channelApi', browser_extension: 'channelBrowserExtension',
  }
  return t(`knowledgeBase.${sources[item.channel || ''] || (item.type === 'url' ? 'channelUrl' : item.type === 'manual' ? 'channelManual' : 'channelUpload')}`)
}
