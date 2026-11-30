<template>
  <div class="form-container">
    <el-card class="form-card">
      <el-switch class="theme-switch-wrapper" v-model="isDark" size="small" inline-prompt :active-icon="Moon"
        :inactive-icon="Sunny" />
      <el-form ref="formRef" :model="formData" :rules="rules" :hide-required-asterisk="true" label-position="top">
        <el-form-item label="文件" prop="fileName">
          <input class="hidden-input" ref="fileInputRef" type="file" accept=".sec" @change="handleFileChange" />
          <el-input v-model="formData.fileName" readonly placeholder="选择文件" @click="triggerFileInput"
            class="cursor-pointer">
            <template #prefix>
              <el-icon>
                <Document />
              </el-icon>
            </template>
          </el-input>
        </el-form-item>

        <el-form-item label="密码" prop="password">
          <el-input v-model="formData.password" type="password" @keyup.enter="handleDecode" placeholder="用于加密或解密"
            clearable show-password @input="onPasswordInput" />
        </el-form-item>

        <el-form-item label="确认密码" prop="confirmPassword">
          <el-input v-model="formData.confirmPassword" type="password" placeholder="用于加密并保存" clearable
            @keyup.enter="handleDownload" />
        </el-form-item>

        <div class="button-group">
          <el-button class="flex-1" type="primary" @click="handleDecode" :loading="decoding">解 密</el-button>
          <el-button class="flex-1" type="success" @click="handleDownload" :loading="encoding">保 存</el-button>
        </div>

        <el-form-item label="选项" prop="label">
          <el-select class="w-full" v-model="formData.label" no-data-text="无数据" placeholder="例如: 账号、密码、记事等"
            @change="handleLabelChange">
            <el-option v-for="item in options" :key="item.label" :label="item.label" :value="item.label" />
          </el-select>
        </el-form-item>

        <el-form-item label="内容（双击全选）" prop="value">
          <el-badge class="w-full" is-dot :hidden="formData.valueDotHidden">
            <el-input v-model="formData.value" class="font-mono" type="textarea" :rows="8" clearable
              placeholder="请输入内容..." @input="handleValueInput" @dblclick="handleDblClickValue" />
          </el-badge>
        </el-form-item>

        <div class="button-group">
          <el-button class="flex-1" type="primary" @click="handleViewValue">查 看</el-button>
          <el-button class="flex-1" type="success" @click="handleAdd">添 加</el-button>
          <el-button class="flex-1" type="warning" @click="handleModify">修 改</el-button>
          <el-button class="flex-1" type="danger" @click="handleDelete">删 除</el-button>
        </div>
      </el-form>
      <footer>Argon2id · AES-256-GCM · 本地加密</footer>
    </el-card>
  </div>

  <el-dialog v-model="addDialogVisible" title="添加" class="add-card" align-center>
    <el-form ref="addFormRef" :model="addForm" :rules="addRules" label-position="top">
      <el-form-item label="名称" prop="label">
        <el-input v-model="addForm.label" placeholder="例如：账号、密码、记事" />
      </el-form-item>
      <el-form-item label="内容（双击全选）" prop="value">
        <el-input v-model="addForm.value" class="font-mono" type="textarea" :rows="6" placeholder="请输入内容..."
          @dblclick="handleDblClickValue" />
      </el-form-item>
    </el-form>
    <template #footer>
      <el-button @click="addDialogVisible = false">取 消</el-button>
      <el-button type="primary" @click="confirmAdd">添 加</el-button>
    </template>
  </el-dialog>
</template>

<script setup>
import { ref, reactive, markRaw } from 'vue'
import { useDark } from '@vueuse/core'
import { Document, Sunny, Moon } from '@element-plus/icons-vue'
import { encryptData, decryptData } from '@/utils/crypto.service';

const isDark = useDark({
  storage: {
    getItem: () => null,
    setItem: () => { },
    removeItem: () => { },
  }
})

const formRef = ref(null)
const fileInputRef = ref(null)
const decoding = ref(false)
const encoding = ref(false)
const options = ref([])

const clearOptions = () => {
  options.value = []
  formData.label = ""
  formData.value = ""
  formData.valueDotHidden = true
}

const formData = reactive({
  fileRaw: null,
  fileName: '',
  password: '',
  confirmPassword: '',
  label: '',
  value: '',
  valueDotHidden: true,
})

const validateConfirmPassword = (rule, value, callback) => {
  if (value === "") {
    callback(new Error('确认密码不能为空'))
  } else if (formData.password !== value) {
    callback(new Error('确认密码不一致'))
  } else {
    callback()
  }
}

const rules = {
  fileName: [
    { required: true, message: '文件不能为空', trigger: 'submit' }
  ],
  password: [
    { required: true, message: '密码不能为空', trigger: 'submit' }
  ],
  confirmPassword: [
    { validator: validateConfirmPassword, trigger: 'submit' }
  ]
}

const sortOptions = () => {
  options.value.sort((a, b) => a.label.localeCompare(b.label, 'zh-CN'))
}

const handleLabelChange = (value) => {
  const item = options.value.find(item => item.label === value)
  if (item) {
    formData.value = item.value
  } else {
    formData.value = ""
  }
  formData.valueDotHidden = true
}

const handleViewValue = () => {
  const item = options.value.find(item => item.label === formData.label)
  if (item) {
    formData.value = item.value
    formData.valueDotHidden = true
  }
}

const addFormRef = ref(null)
const addDialogVisible = ref(false)
const addForm = reactive({
  label: '',
  value: ''
})
const addRules = {
  label: [{ required: true, message: '名称不能为空', trigger: 'blur' }],
  value: [{ required: true, message: '内容不能为空', trigger: 'blur' }]
}

const handleAdd = () => {
  addForm.label = ''
  addForm.value = ''
  addDialogVisible.value = true
}

const confirmAdd = async () => {
  if (!addFormRef.value) return
  await addFormRef.value.validate(async valid => {
    if (!valid) return
    const label = addForm.label.trim()
    const val = addForm.value.trim()
    const exist = options.value.find(x => x.label === label)
    if (exist) {
      ElMessage.warning('该名称已存在')
      return
    }
    options.value.push({ label, value: val })
    sortOptions()
    addDialogVisible.value = false
    ElMessage.success("添加成功")

    formData.label = label
    formData.value = val
    formData.valueDotHidden = true
  })
}

const handleModify = () => {
  const label = formData.label.trim()
  const item = options.value.find(item => item.label === label)
  if (!item) {
    ElMessage.warning('名称不存在')
    return
  }
  const val = formData.value.trim()
  if (!val) {
    ElMessage.warning('内容不能为空')
    return
  }
  ElMessageBox.confirm('确认修改：' + label, '', {
    cancelButtonText: "取 消",
    confirmButtonText: '确 认',
    type: 'warning',
  }).then(() => {
    item.value = val
    formData.valueDotHidden = true
    ElMessage.success("修改成功")
  }).catch(() => { })
}

const handleDelete = () => {
  if (!formData.label) return
  ElMessageBox.confirm('确认删除：' + formData.label, '', {
    cancelButtonText: "取 消",
    confirmButtonText: '确 认',
    type: 'warning',
  }).then(() => {
    options.value = options.value.filter(item => item.label !== formData.label)
    if (options.value.length) {
      formData.label = options.value[0].label
      formData.value = ""
    } else {
      formData.label = ""
      formData.value = ""
    }
    formData.valueDotHidden = true
    ElMessage.success("删除成功")
  }).catch(() => { })
}

const handleValueInput = (value) => {
  if (!value.length) {
    formData.valueDotHidden = true
    return
  }
  formData.valueDotHidden = false
}

const handleDblClickValue = (event) => {
  event.target.select()
}

const triggerFileInput = () => { fileInputRef.value?.click() }

const handleFileChange = (event) => {
  const files = event.target.files
  if (files && files.length > 0) {
    formData.fileRaw = markRaw(files[0])
    formData.fileName = files[0].name
  }
  event.target.value = ''
  clearOptions()
}

const onPasswordInput = () => {
  if (formData.confirmPassword) {
    formRef.value?.validateField('confirmPassword')
  }
}

const handleDecode = async () => {
  if (!formRef.value) return
  formRef.value.validateField(['fileName', 'password'], async (isValid) => {
    if (isValid) {
      try {
        if (formData.fileRaw) {
          decoding.value = true
          const encryptedContent = await readFileAsText(formData.fileRaw)
          const jsonString = await decryptData(encryptedContent, formData.password)
          const parsed = JSON.parse(jsonString)
          if (!Array.isArray(parsed)) throw new Error('格式错误')
          options.value = parsed
          sortOptions()
          if (options.value.length) {
            formData.label = options.value[0].label
            formData.value = ""
          } else {
            formData.label = ""
            formData.value = ""
          }
          ElMessage.success('解密成功')
        }
      } catch (error) {
        clearOptions()
        console.error(error)
        ElMessage.error('密码或文件错误')
      } finally {
        decoding.value = false
      }
    } else {
      setTimeout(() => {
        formRef.value?.clearValidate()
      }, 3000)
    }
  })
}

const handleDownload = async () => {
  if (!options.value.length) {
    ElMessage.warning('暂无数据可保存')
    return
  }
  if (!formRef.value) return
  formRef.value.validateField(['password', 'confirmPassword'], async (isValid) => {
    if (isValid) {
      try {
        encoding.value = true
        const jsonString = JSON.stringify(options.value)
        const encryptedBase64Result = await encryptData(jsonString, formData.password)
        const blob = new Blob([encryptedBase64Result], { type: 'application/octet-stream' })
        const downloadUrl = URL.createObjectURL(blob)
        const downloadLink = document.createElement('a')
        downloadLink.href = downloadUrl
        downloadLink.download = newFileName()
        document.body.appendChild(downloadLink)
        downloadLink.click()
        document.body.removeChild(downloadLink)
        URL.revokeObjectURL(downloadUrl)
        ElMessage.success('加密文件已下载')
      } catch (error) {
        console.error(error)
        ElMessage.error('加密并下载出现未知错误')
      } finally {
        encoding.value = false
      }
    } else {
      setTimeout(() => {
        formRef.value?.clearValidate()
      }, 3000)
    }
  })
}

const newFileName = () => {
  const now = new Date()
  const month = String(now.getMonth() + 1).padStart(2, '0')
  const date = String(now.getDate()).padStart(2, '0')
  const hours = String(now.getHours()).padStart(2, '0')
  const minutes = String(now.getMinutes()).padStart(2, '0')
  const timeStamp = `${month}${date}${hours}${minutes}`

  let cleanName = formData.fileName.trim()

  if (!cleanName) {
    return `${timeStamp}.sec`
  }
  if (!cleanName.endsWith('.sec')) {
    return `${cleanName}_${timeStamp}.sec`
  }
  const timeRegex = /(_)?(\d{8})(?=\.sec$)/
  if (timeRegex.test(cleanName)) {
    return cleanName.replace(timeRegex, (match, p1) => {
      return p1 ? `_${timeStamp}` : timeStamp
    })
  } else {
    const lastIndex = cleanName.lastIndexOf('.sec')
    const prefix = cleanName.substring(0, lastIndex)
    return `${prefix}_${timeStamp}.sec`
  }
}

const readFileAsText = (file) => {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = (e) => resolve(e.target.result)
    reader.onerror = reject
    reader.readAsText(file)
  })
}
</script>

<style scoped>
.font-mono {
  font-family: "Cascadia Code", "JetBrains Mono", "SF Mono", Consolas, Menlo,
    "DejaVu Sans Mono", "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei",
    monospace;
}

.theme-switch-wrapper {
  position: absolute;
  right: 20px;
  top: 20px;
  width: fit-content;
}

.hidden-input {
  display: none;
}

.cursor-pointer :deep(.el-input__inner) {
  cursor: pointer;
}

.form-container {
  display: flex;
  justify-content: center;
  align-items: center;
  min-height: 100vh;
  background-color: var(--el-bg-color-page);
  padding: 16px;
  box-sizing: border-box;
}

.form-card {
  width: 100%;
  max-width: 500px;
  border-radius: 12px;
  box-shadow: 0 4px 12px rgba(0, 0, 0, 0.05);
  position: relative;
}

.w-full {
  width: 100%;
}

.button-group {
  display: flex;
  gap: 16px;
  margin-bottom: 18px;
}

.button-group :deep(.el-button) {
  margin-left: 0px;
}

.flex-1 {
  flex: 1;
}

footer {
  user-select: none;
  text-align: center;
  font-size: 0.75rem;
  color: #6b7280;
}

:deep(.el-form-item__label) {
  user-select: none;
}

:deep(.el-input__inner::placeholder),
:deep(.el-textarea__inner::placeholder) {
  user-select: none;
}

@media (max-width: 480px) {
  .form-container {
    padding: 8px;
    align-items: flex-start;
  }

  .form-card {
    border-radius: 8px;
    border: none;
  }
}
</style>

<style>
.el-dialog__title {
  user-select: none;
}

.add-card {
  width: 90% !important;
  max-width: 420px !important;
}

@media (max-width: 480px) {
  .add-card {
    width: 94% !important;
  }

  .el-message-box {
    width: 84% !important;
  }
}
</style>