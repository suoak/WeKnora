// Lean TDesign entry for the component fixture.
//
// Importing the package barrel (`tdesign-vue-next`) or `dist/tdesign.css`
// makes Vite's dependency optimizer crawl the whole component library
// (hundreds of modules and stylesheets) before the fixture can render.
// WorkspaceScopeSelector only uses Popup, Icon and Loading.
import { Loading } from 'tdesign-vue-next/es/loading/index.mjs'
import { Icon } from 'tdesign-vue-next/es/icon/index.mjs'
import { Popup } from 'tdesign-vue-next/es/popup/index.mjs'
import 'tdesign-vue-next/es/style/index.css'
import 'tdesign-vue-next/es/popup/style/index.css'
import 'tdesign-vue-next/es/loading/style/index.css'
import 'tdesign-icons-vue-next/esm/style/index.css'

export default {
  install(app: { use: (plugin: unknown) => unknown }) {
    app.use(Popup)
    app.use(Loading)
    app.use(Icon)
  },
}

export { MessagePlugin } from 'tdesign-vue-next/es/message/plugin.mjs'
