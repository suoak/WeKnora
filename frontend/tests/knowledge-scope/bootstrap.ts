import { createApp } from 'vue'
import { createPinia } from 'pinia'
import TDesign from 'tdesign-vue-next'
import 'tdesign-vue-next/dist/tdesign.css'
import '../../src/assets/theme/theme.css'
import '../../src/assets/theme/tdesign-overrides.less'
import i18n from '../../src/i18n'
import FixtureApp from './FixtureApp.vue'
import { installTDesignIconOfflineGuard } from '../../src/utils/tdesign-icon-offline'
import { initTheme } from '../../src/composables/useTheme'
import { initFont } from '../../src/composables/useFont'

installTDesignIconOfflineGuard()
initTheme()
initFont()
i18n.global.locale.value = 'zh-CN'

createApp(FixtureApp).use(createPinia()).use(i18n).use(TDesign).mount('#app')
