<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue';
import type { FormInstanceFunctions, FormRule } from 'tdesign-vue-next';
import { useAuthStore } from '@/store/modules/auth';
import StarterLanguageSwitcher from '@/components/starter/LanguageSwitcher.vue';
import {useRoute,useRouter} from 'vue-router';
import {oidcAvailable} from '@/service/api/goddi/auth';
import { $t } from '@/locales';

defineOptions({ name: 'LoginPage' });

const authStore = useAuthStore();

const formRef = ref<FormInstanceFunctions | null>(null);
const loading = ref(false);
const errorMsg = ref('');
const showTotp = ref(false);

const formData = reactive({
  username: '',
  password: '',
  totp_code: ''
});

const rules = computed<Record<string, FormRule[]>>(() => ({
  username: [{ required: true, message: $t('auth.usernameRequired'), type: 'error' }],
  password: [{ required: true, message: $t('auth.passwordRequired'), type: 'error' }]
}));

const route=useRoute();
const router=useRouter();
const federated=ref(false);
const secondFactor=ref(false);
function signIn(){window.location.assign('/api/v1/auth/oidc/start')}
async function exchange(){
  loading.value=true;
  try{await authStore.completeSSO(formData.totp_code||undefined)}
  catch{errorMsg.value=$t('ddi.signInDenied');secondFactor.value=false;formData.totp_code=''}
  finally{loading.value=false}
}
onMounted(async()=>{
  const step=route.query.oidc;
  try{federated.value=(await oidcAvailable()).enabled}catch{return}
  if(!federated.value||!step)return;
  await router.replace({path:route.path,query:{}});
  if(step==='finish'){await exchange();return}
  if(step==='otp'){secondFactor.value=true;return}
  errorMsg.value=$t('ddi.signInDenied');
});

const year = new Date().getFullYear();

async function handleLogin() {
  if (loading.value) return;
  if(secondFactor.value){await exchange();return}
  const valid = await formRef.value?.validate();
  if (valid !== true) return;

  loading.value = true;
  errorMsg.value = '';

  try {
    await authStore.login(formData.username, formData.password, formData.totp_code || undefined);
  } catch (err: unknown) {
    const errMessage = err instanceof Error ? err.message : $t('auth.loginFailed');
    const lower = errMessage.toLowerCase();
    if (lower.includes('totp') || lower.includes('2fa') || lower.includes('two-factor') || lower.includes('验证码')) {
      showTotp.value = true;
    }
    errorMsg.value = errMessage;
  } finally {
    loading.value = false;
  }
}
</script>

<template>
  <div class="login-wrapper">
    <!--
 Pre-auth language entry: the console header (and its switcher) only
         exists after login, and the anonymous storage scope never receives a
         language, so without this the English login page was unreachable.
-->
    <div class="login-lang">
      <StarterLanguageSwitcher />
    </div>
    <div class="login-container">
      <div class="title-container">
        <div class="ddi-mark"><TIcon name="layers" size="34px" /></div>
        <h1 class="title">{{ $t('system.title') }}</h1>
        <div class="sub-title">
          <span class="tip">{{ $t('system.loginSubtitle') }}</span>
        </div>
      </div>

      <div class="item-container">
        <TButton v-if="federated&&!secondFactor" theme="primary" block size="large" :disabled="loading" @click="signIn">{{ $t('ddi.signInOIDC') }}</TButton>
        <p v-if="secondFactor">{{ $t('ddi.signInCode') }}</p>
        <TForm ref="formRef" :data="formData" :rules="rules" label-align="top" @submit="handleLogin">
          <TFormItem v-if="!secondFactor" name="username" :label-width="0">
            <TInput
              v-model="formData.username"
              size="large"
              clearable
              autocomplete="username"
              :aria-label="$t('auth.username')"
              :placeholder="$t('auth.username')"
            >
              <template #prefix-icon><TIcon name="user" /></template>
            </TInput>
          </TFormItem>

          <TFormItem v-if="!secondFactor" name="password" :label-width="0">
            <TInput
              v-model="formData.password"
              size="large"
              type="password"
              autocomplete="current-password"
              :aria-label="$t('auth.password')"
              :placeholder="$t('auth.password')"
              @enter="handleLogin"
            >
              <template #prefix-icon><TIcon name="lock-on" /></template>
            </TInput>
          </TFormItem>

          <TFormItem v-if="showTotp||secondFactor" name="totp_code" :label-width="0">
            <TInput
              v-model="formData.totp_code"
              size="large"
              :aria-label="$t('auth.totpCode')"
              :placeholder="$t('auth.totpCode')"
              @enter="handleLogin"
            >
              <template #prefix-icon><TIcon name="secured" /></template>
            </TInput>
          </TFormItem>

          <TAlert v-if="errorMsg" theme="error" role="alert" :message="errorMsg" class="login-error" />

          <div class="btn-container">
            <TButton :theme="federated&&!secondFactor?'default':'primary'" size="large" block :loading="loading" type="submit">
              {{ federated&&!secondFactor?$t('ddi.signInEmergency'):$t('auth.login') }}
            </TButton>
          </div>
        </TForm>
        <TButton v-if="secondFactor" variant="text" @click="secondFactor=false;formData.totp_code=''">{{ $t('ddi.signInReturn') }}</TButton>
      </div>
    </div>

    <div class="copyright">Copyright © 2024-{{ year }} GoDDI Inc. All Rights Reserved.</div>
  </div>
</template>

<style scoped>
.login-wrapper {
  min-height: 100dvh;
  display: grid;
  place-items: center;
  padding: 84px 20px;
  box-sizing: border-box;
  position: relative;
  background: radial-gradient(ellipse at 50% 20%,var(--td-brand-color-1),transparent 72%), var(--shell-content-bg);
}
.login-container {
  width: min(100%, 430px);
  box-sizing: border-box;
  padding: clamp(24px,5vw,44px);
  background: var(--td-bg-color-container);
  border-radius: 24px;
  border: 1px solid var(--shell-border);
  box-shadow: 0 18px 60px rgba(28,56,96,.08);
}
.login-lang { position: absolute; top: 24px; right: 28px; }
.title-container { text-align: center; }
.ddi-mark { width: 56px; height: 56px; border-radius: 16px; }
.title { margin: 18px 0 4px; font-size: 26px; line-height: 1.4; font-weight: 650; letter-spacing: -.6px; }
.sub-title, .copyright { font-size: 13px; color: var(--td-text-color-secondary); }
.copyright { position: absolute; bottom: 24px; text-align: center; }
.item-container { margin-top: 32px; }
.item-container :deep(.t-input), .btn-container :deep(.t-button) { height: 46px; border-radius: 10px; }
.btn-container { margin-top: 28px; }
.login-error { margin-bottom: 16px; }
</style>
